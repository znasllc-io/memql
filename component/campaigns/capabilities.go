package campaigns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/email"
)

// capabilities.go -- the DSL-callable surface.
//
// # Why starting a send is a BUILTIN and not a mutation
//
// Everything else an operator does to a campaign is a plain mutation, and
// that is the right default. Starting a send is the case where it is not,
// for two reasons that a mutation body cannot express:
//
//  1. A PREFLIGHT that spans several rows. Is a sender configured on this
//     node? Is one-click unsubscribe configured? Is the template marked
//     ready? Is the audience non-empty and inside the ceiling? Each is a
//     read, and a mutation cannot read. Discovering any of them 4000
//     messages in is strictly worse than refusing at the button.
//
//  2. TWO WRITES, one of which crosses an authorization boundary. The
//     campaign moves to `sending` (the operator's own row) and a
//     clusterOwner-tier send job is created (the engine's row). One write
//     per mutation body is the language's contract, and the usual answer
//     -- an automation on the first write -- does not work here: the
//     automation actor is neither the owner nor a cluster owner, so it
//     could not write the job, and making the job writable by it would
//     mean making it writable by anyone.
//
// Actions read the campaign under the caller's identity and require update
// permission on data in its organization. Job owner, audience and template
// come from that persisted row. Shared read access alone cannot send mail.

// IntegrationName identifies the provider.
func (w *Worker) IntegrationName() string { return "campaigns" }

// Capabilities returns the DSL-callable operations.
func (w *Worker) Capabilities() []memql.IntegrationCapability {
	ops := map[string]workflowhost.Operation{}
	for _, name := range campaignWorkflowCapabilities() {
		ops[name] = nil
	}
	return append([]memql.IntegrationCapability{
		{Name: "describeJourney", Description: "Draft an email automation for review without saving.", Handler: w.handleDescribeJourney},
		{Name: "saveJourney", Description: "Save a revision of an email automation.", Handler: w.handleSaveJourney},
		{Name: "addRecipient", Description: "Add one person to an audience once, refusing an address already in it.", Handler: w.handleAddRecipient},
		{Name: "setRecipientSubscription", Description: "Change a person's subscription, routing a pending person's confirmation through the confirmation path.", Handler: w.handleSetRecipientSubscription},
		{Name: "retryEnrollments", Description: "Start failed email automation runs again.", Handler: w.handleRetryEnrollments},
		{Name: "setJourneyState", Description: "Turn an email automation on, pause or archive it.", Handler: w.handleSetJourneyState},
		{Name: "stageOperationalEmail", Description: "Render a published operational rule template into the server outbox.", Handler: w.handleStageOperationalEmail},
		{Name: "configureTestAudience", Description: "Configure the organization testing audience.", Handler: w.handleConfigureTestAudience},
		{Name: "testAudienceSend", Description: "Queue a test through the normal campaign worker.", Handler: w.handleTestAudienceSend},
		{Name: "sendingReadiness", Description: "Check the selected organization's sender and unsubscribe setup without sending mail.", Handler: w.handleSendingReadiness},
		{Name: "configureNewsletter", Description: "Bind a deployable to its organization's audience and reviewed welcome template.", Handler: w.handleConfigureNewsletter},
		{Name: "subscribe", Description: "Record an explicit storefront opt-in and queue one welcome.", Handler: w.handleSubscribe},
		{Name: "retryNewsletterWelcome", Description: "Recheck a blocked welcome without repeating an uncertain delivery attempt.", Handler: w.handleRetryNewsletterWelcome},
		{Name: "configureSeries", Description: "Save, pause or resume a recurring campaign under current organization authority.", Handler: w.handleConfigureSeries},
		{Name: "saveTemplate", Description: "Save or publish the reviewed revision of an organization email template.", Handler: w.handleSaveTemplate},
		{Name: "createTemplateFromLayout", Description: "Create a draft email template from a built-in layout, with the organization's brand applied.", Handler: w.handleCreateTemplateFromLayout},
		{Name: "saveLayout", Description: "Save an organization email layout on the reviewed revision, or archive or restore it.", Handler: w.handleSaveLayout},
		// PreserveOrder: the picker lists the built-in layouts first, in catalogue
		// order, and then the organization's own, newest first. A builtin's nodes
		// are keyed by id, which sorts them; the flag is what keeps this order.
		{Name: "emailLayouts", Description: "List the email layouts an organization can start from: the built-in layouts, then its own.", Handler: w.handleEmailLayouts, PreserveOrder: true},
		{Name: "layoutCatalogue", Description: "List the built-in email layouts with their category and outline.", Handler: w.handleLayoutCatalogue, PreserveOrder: true},
		{Name: "renderEmail", Description: "Render an email document for preview, embedding the pictures the caller can read. Saves and sends nothing.", Handler: w.handleRenderEmail},
		{Name: "saveBrandKit", Description: "Save an organization's brand kit on the reviewed revision, answering its contrast and size warnings.", Handler: w.handleSaveBrandKit},
		{Name: "brandPreview", Description: "Render a built-in layout with a brand kit for preview, with the kit's warnings. Saves nothing.", Handler: w.handleBrandPreview},
		{Name: "composeContext", Description: "What a running email composition writes into: its layout, brand slots, material pictures and picture budget. Saves nothing.", Handler: w.handleComposeContext},
		{Name: "composeRender", Description: "Render a running email composition in its brand-applied layout, with its issues. Saves nothing.", Handler: w.handleComposeRender},
		{Name: "composeSubmit", Description: "Save a running email composition as its template's draft and finish it. Never publishes.", Handler: w.handleComposeSubmit},
		{Name: "runComposition", Description: "Run an email composition, the step of the composeEmailRun template: file its material, hand it with three tools to the email composer on the Apps route, and settle the composition when the composer is done. Never publishes.", Handler: w.handleRunComposition},
		{Name: "composeEmail", Description: "Start an email composition: create a draft template from a built-in layout with the organization's brand kit, marked writing, and open its goal on the Apps route, where MemQL writes the email in Claude Code on the caller's machine. Answers at once. Never publishes.", Handler: w.handleComposeEmail},
		{Name: "seedPackageEmail", Description: "Sync a package's email files into an organization. Called only by the package deploy.", Handler: w.handleSeedPackageEmail},
		{Name: "usePackageVersion", Description: "Make a waiting package version current.", Handler: w.handlePackageEmailNotYet},
		{Name: "dismissPackageVersion", Description: "Set aside a waiting package version.", Handler: w.handlePackageEmailNotYet},
		{Name: "exportEmail", Description: "Export an organization's emails as package files.", Handler: w.handlePackageEmailNotYet},
		{Name: "cancelComposition", Description: "Cancel a writing email composition: ask its goal to stop and fail the composition as Cancelled. The draft stays.", Handler: w.handleCancelComposition},
		{Name: "retryComposition", Description: "Start a failed email composition again with the request it recorded, under a new goal on the Apps route.", Handler: w.handleRetryComposition},
		{
			Name:        "startSend",
			Description: "Preflight and start a campaign send. Refuses rather than partially sending when the sender, one-click unsubscribe, template or audience is not ready.",
			Handler:     w.handleStartSend,
			ArgsSchema: map[string]string{
				"campaignId": "string (required) - the campaign to send",
			},
		},
		{
			Name:        "scheduleSend",
			Description: "Commit a campaign to a time and enqueue the send job that fires at it. Runs the same preflight as startSend, so a schedule that could never send is refused now rather than at 3am.",
			Handler:     w.handleScheduleSend,
			ArgsSchema: map[string]string{
				"campaignId":  "string (required) - the campaign to schedule",
				"scheduledAt": "string (required) - RFC 3339 instant the send should begin at",
			},
		},
		{
			Name:        "pauseSend",
			Description: "Pause a running campaign send. The delivery ledger is untouched, so resuming continues where it stopped.",
			Handler:     w.handlePauseSend,
			ArgsSchema: map[string]string{
				"campaignId": "string (required) - the campaign to pause",
			},
		},
		{
			Name:        "resumeSend",
			Description: "Resume a paused campaign send.",
			Handler:     w.handleResumeSend,
			ArgsSchema: map[string]string{
				"campaignId": "string (required) - the campaign to resume",
			},
		},
		{
			Name:        "suppress",
			Description: "Add an address to the cluster-wide do-not-mail list. Admin only: the list spans every operator. The address is digested, never stored.",
			Handler:     w.handleSuppress,
			ArgsSchema: map[string]string{
				"email":  "string (required) - the address to suppress",
				"reason": "string (optional) - unsubscribed | hard_bounce | complaint | manual (default manual)",
				"note":   "string (optional) - provenance, never the address",
			},
		},
		{
			Name:        "ingestFeedback",
			Description: "Read a provider's bounce / complaint webhook off a staged v1:platform:inboundRequest row and apply it. Gated by configuration rather than by role: the source must be listed in MEMQL_CAMPAIGNS_FEEDBACK_SOURCES and the delivery must have been signature-verified.",
			Handler:     w.handleIngestFeedback,
			ArgsSchema: map[string]string{
				"inboundRequestId": "string (required) - the staged v1:platform:inboundRequest row to read",
			},
		},
		{
			Name:        "recordFeedback",
			Description: "Record a bounce or complaint report from the mail provider. Admin only. A hard bounce or complaint suppresses the address cluster-wide; a soft bounce is recorded and does not.",
			Handler:     w.handleRecordFeedback,
			ArgsSchema: map[string]string{
				"email":      "string (required) - the address the provider reported",
				"kind":       "string (required) - hard_bounce | soft_bounce | complaint",
				"campaignId": "string (optional) - the campaign the report came from",
				"note":       "string (optional) - the provider's classification",
			},
		},
		{
			Name:        "importRecipients",
			Description: "Import recipients into an audience from a CSV already uploaded to the Library. Read server-side under the caller's own actor, so an artifact the caller cannot read is not found. A header row naming `email` is required; every other column lands verbatim in the recipient's fields. Refuses the WHOLE import when the resulting roster would exceed MEMQL_CAMPAIGNS_MAX_AUDIENCE rather than truncating.",
			Handler:     w.handleImportRecipients,
			ArgsSchema: map[string]string{
				"audienceId": "string (required) - the audience to import into",
				"artifactId": "string (required) - v1:library:artifact.id of the uploaded CSV",
				"hasHeader":  "bool (optional) - must be true or omitted; the column mapping IS the header",
			},
		},
		{
			Name:        "testSend",
			Description: "Send one test copy of a campaign to a named address. Writes no delivery row and touches no counter; consumes the ordinary send-rate bucket. Returns the merge tags it could not resolve. Deliberately works on a campaign that has already been sent.",
			Handler:     w.handleTestSend,
			ArgsSchema: map[string]string{
				"campaignId": "string (required) - the campaign to render",
				"to":         "string (required) - where to send the test; never defaults to the caller",
			},
		},
		{
			Name:        "stats",
			Description: "The outcome breakdown for one campaign, computed server-side. Every bucket that can be an exact count is one. Unique opens and clicks are folded from a bounded read and are reported as UNMEASURED rather than as a wrong number when that bound is reached; soft bounces are absent entirely, because nothing measures them per campaign.",
			Handler:     w.handleStats,
			ArgsSchema: map[string]string{
				"campaignId": "string (required) - the campaign to report on",
			},
		},
		{
			Name:        "sendToRecipient",
			Description: "Send ONE message to ONE audience recipient through the campaign machinery: suppression checked at the point of send, the RFC 8058 unsubscribe pair attached, the resolved sending identity applied, and the outcome ledgered. The marketing lane's primitive for event-triggered mail; deliberately not a free-form sendEmail.",
			Handler:     w.handleSendToRecipient,
			ArgsSchema: map[string]string{
				"templateId":       "string (required) - v1:campaigns:template.id supplying the subject and bodies",
				"recipientId":      "string (required) - v1:campaigns:recipient.id to send to",
				"senderIdentityId": "string (optional) - an identity in the recipient's organization; omission resolves that organization's configured sender",
				"requestId":        "string (optional) - stable identifier for one intended message; retries return its durable receipt",
				"emailRuleId":      "string (optional) - the rule this send came from; also names the audience to resolve the recipient in",
			},
		},
		{
			Name: "sendOrderMessage",
			Description: "Send ONE message an ORDER entitles to that order's buyer (the third shape: neither this cluster's own people nor a list): " +
				"the address is read off the mirrored order, never passed; the suppression list, the RFC 8058 pair, the organization's sender " +
				"and the ledger are the marketing lane's; no subscription is asked. Trusted jobs only (internal origin).",
			Handler: w.handleSendOrderMessage,
			ArgsSchema: map[string]string{
				"storeId":             "string (required) - the store the order was placed on",
				"orderGid":            "string (required) - the mirrored order whose buyer is mailed",
				"accountId":           "string (optional) - the store's organization; the template and sender must belong to it",
				"templateId":          "string (required) - the reviewed template, its {{fields.<key>}} tags filled from fields",
				"requestId":           "string (required) - stable identifier for this one message; a retry returns its receipt",
				"expectedEmailDigest": "string (optional) - binds this request to the original buyer; a changed authoritative recipient refuses the send",
				"fields":              "object (optional) - text values for the template's {{fields.<key>}} tags",
				"senderIdentityId":    "string (optional) - an identity in the organization; omission resolves its configured sender",
			},
		},
		{
			Name: "sendRowMessage",
			Description: "Send ONE message about one person's own request to the person a pack's row names (the row lane): the address, the organization " +
				"and the fields come from the resolver the row's concept registered in Go, never from an argument; a published transactional template; " +
				"no unsubscribe; a bounce, a complaint or a block skips it, an unsubscribe does not. A send that is refused or that fails answers a code " +
				"and a sentence a person reads, and nothing of the lane's own error. Trusted jobs only (internal origin).",
			Handler: w.handleSendRowMessage,
			ArgsSchema: map[string]string{
				"rowConcept":       "string (required) - a concept registered for the row lane",
				"rowId":            "string (required) - the row whose person is mailed",
				"accountId":        "string (required) - the row's organization; the template, the sender and the resolver's answer must be its",
				"kind":             "string (required) - which message about the row; handed to the resolver",
				"templateId":       "string (required) - a published transactional template",
				"requestId":        "string (required) - stable identifier for this one message; a retry returns its receipt",
				"senderIdentityId": "string (optional) - an identity in the organization; omission resolves its configured sender",
			},
		},
		{
			Name:        "rowSender",
			Description: "The sender a row lane message for one organization would go out as: {ready, fromName, address, reason, code, readFailed, noneChosen}, resolved as the send resolves it; code, readFailed and noneChosen say in fields what the sentence says, for a caller to decide on. Trusted jobs only (internal origin).",
			Handler:     w.handleRowSender,
			ArgsSchema: map[string]string{
				"accountId":        "string (required) - the organization the messages are sent for",
				"senderIdentityId": "string (optional) - the identity chosen; empty is resolved as a send with none named is",
			},
		},
		{
			Name:          "rowMessageStatus",
			Description:   "The outcome of row lane messages, one row per request id: {requestId, status, skipReason, skipSentence, providerStatus, sentAt}; skipSentence is a skip's reason as a person reads it. Trusted jobs only (internal origin).",
			Handler:       w.handleRowMessageStatus,
			PreserveOrder: true,
			ArgsSchema: map[string]string{
				"requestIds": "list (required) - the request ids the messages were sent under",
				"accountId":  "string (required) - the organization the messages were sent for; another organization's request ids answer nothing",
			},
		},
	}, workflowhost.ScopedCapabilities(ops)...)
}

func (w *Worker) handleStartSend(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	campaignID := memql.BareShortId(strings.TrimSpace(argString(args, "campaignId")))
	if campaignID == "" {
		return nil, fmt.Errorf("campaigns.startSend: campaignId is required")
	}
	actorID := strings.TrimSpace(callerUserID(ctx))
	if actorID == "" {
		return nil, fmt.Errorf("campaigns.startSend: no caller identity; a send is always started by somebody")
	}

	// Read under the caller's context; preflight also requires organization
	// update permission before creating a job.
	campaign, found, err := w.store.CampaignByID(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("campaigns.startSend: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("campaigns.startSend: campaign %q not found", campaignID)
	}
	if err := sendableStatus("startSend", campaign.Status); err != nil {
		return nil, err
	}
	recipients, snapshot, err := w.preflight(ctx, "startSend", campaign)
	if err != nil {
		return nil, err
	}

	// Job first, campaign second. If the process dies between the two,
	// the job exists and the campaign is not `sending` -- the worker reads
	// that as "not authorized to send" and pauses the job, which is inert.
	// The other order would leave a campaign marked `sending` with no job,
	// which looks like a stalled send and has nothing to resume.
	if err := w.store.EnqueueSend(w.systemActorContext(ctx), SendJob{
		CampaignID:          campaign.ID,
		CampaignOwnerUserID: campaign.OwnerUserID,
		// The client tie, copied off the same campaign row the owner came
		// from (epic memql#5165, section J), so the tracking path can stamp
		// an engagement event without a second read.
		CampaignAccountID: campaign.AccountID,
		AudienceID:        campaign.AudienceID,
		TemplateID:        campaign.TemplateID,
		TemplateSnapshot:  &snapshot,
	}); err != nil {
		return nil, fmt.Errorf("campaigns.startSend: %w", err)
	}
	if err := w.store.SetCampaignStatus(ctx, "startCampaign", campaign.ID); err != nil {
		return nil, fmt.Errorf("campaigns.startSend: %w", err)
	}

	return resultNode("campaignSendStarted", map[string]any{
		"campaignId": campaign.ID,
		"audienceId": campaign.AudienceID,
		"recipients": recipients,
		"status":     "sending",
	})
}

// handleScheduleSend commits a campaign to a time (memql#3459).
//
// # Why this is a builtin rather than the scheduleCampaign mutation alone
//
// The mutation writes the operator's intended time onto their own row, and
// before this it wrote nothing else -- which is exactly why a scheduled
// campaign never fired. Something has to record the intent where the ENGINE
// can find it, and "find it" is the hard word: `campaign` is owned-tier, so
// no actor can scan across operators for due rows. The engine's own
// clusterOwner-tier send job is the only row a worker can find without
// already knowing whose it is, so the schedule is written there, by Go
// holding a campaign it read under the caller's actor.
//
// # The preflight runs NOW, not at the scheduled time
//
// Both, in fact -- the worker re-checks at fire time, because hours pass. But
// running it here is the point of the feature: a schedule whose template is
// still a draft, whose audience is empty or whose node has no configured
// sender is a send that was never going to happen, and the operator finds
// that out while they are looking at the screen rather than the next morning.
func (w *Worker) handleScheduleSend(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	campaignID := memql.BareShortId(strings.TrimSpace(argString(args, "campaignId")))
	if campaignID == "" {
		return nil, fmt.Errorf("campaigns.scheduleSend: campaignId is required")
	}
	raw := strings.TrimSpace(argString(args, "scheduledAt"))
	if raw == "" {
		return nil, fmt.Errorf("campaigns.scheduleSend: scheduledAt is required; to send now, use campaignStartSend")
	}
	when, err := parseScheduledAt(raw)
	if err != nil {
		return nil, fmt.Errorf("campaigns.scheduleSend: %w", err)
	}
	if strings.TrimSpace(callerUserID(ctx)) == "" {
		return nil, fmt.Errorf("campaigns.scheduleSend: no caller identity; a send is always scheduled by somebody")
	}

	// Read under the caller's context, then apply the same organization
	// update permission check as startSend before creating a job.
	campaign, found, err := w.store.CampaignByID(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("campaigns.scheduleSend: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("campaigns.scheduleSend: campaign %q not found", campaignID)
	}
	if err := sendableStatus("scheduleSend", campaign.Status); err != nil {
		return nil, err
	}

	// A time already past would fire on the very next tick, which is a
	// confusing way to spell "send now" and is far more often a typo in the
	// year or the timezone. The slack absorbs the round trip and a little
	// clock skew between the operator's browser and the node.
	if now := w.nowUTC(); when.Before(now.Add(-scheduleBackdateSlack)) {
		return nil, fmt.Errorf(
			"campaigns.scheduleSend: %s is in the past (it is now %s). To send immediately, use campaignStartSend",
			when.Format(time.RFC3339), now.Format(time.RFC3339))
	}

	recipients, snapshot, err := w.preflight(ctx, "scheduleSend", campaign)
	if err != nil {
		return nil, err
	}

	// Job first, campaign second, for the reason startSend gives: a crash
	// between the two leaves a `scheduled` job under a campaign that is still
	// a draft, and the promotion refuses to fire from `draft`. Inert. The
	// other order would leave a campaign promising a send with no job behind
	// it, which is the shape this issue is about.
	if err := w.store.EnqueueSend(w.systemActorContext(ctx), SendJob{
		CampaignID:          campaign.ID,
		CampaignOwnerUserID: campaign.OwnerUserID,
		CampaignAccountID:   campaign.AccountID,
		AudienceID:          campaign.AudienceID,
		TemplateID:          campaign.TemplateID,
		TemplateSnapshot:    &snapshot,
		Status:              "scheduled",
		ScheduledAt:         when,
	}); err != nil {
		return nil, fmt.Errorf("campaigns.scheduleSend: %w", err)
	}
	if err := w.store.ScheduleCampaign(ctx, campaign.ID, when); err != nil {
		return nil, fmt.Errorf("campaigns.scheduleSend: %w", err)
	}

	return resultNode("campaignSendScheduled", map[string]any{
		"campaignId":  campaign.ID,
		"audienceId":  campaign.AudienceID,
		"recipients":  recipients,
		"scheduledAt": when.Format(time.RFC3339),
		"status":      "scheduled",
	})
}

// scheduleBackdateSlack is how far into the past a scheduled time may sit
// before it is read as a mistake rather than as "now".
const scheduleBackdateSlack = 5 * time.Minute

// parseScheduledAt accepts the two spellings a UI produces: a full RFC 3339
// instant, and the offset-less form an <input type="datetime-local"> emits.
// The second is read as UTC and said so in the builtin's documentation --
// guessing a local zone from a server's TZ would make the same string mean
// different moments on different nodes.
func parseScheduledAt(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("scheduledAt %q is not an RFC 3339 instant (e.g. 2026-08-14T09:00:00Z)", raw)
}

// sendableStatus refuses the campaign states from which neither starting nor
// scheduling a send is meaningful. Shared so the two entry points cannot
// drift into disagreeing about which those are.
func sendableStatus(op, status string) error {
	switch status {
	case "sending":
		return fmt.Errorf("campaigns.%s: campaign is already sending; use resumeSend after a pause", op)
	case "sent":
		return fmt.Errorf("campaigns.%s: campaign has already been sent. Re-sending means authoring a new campaign -- "+
			"the delivery ledger is per (campaign, recipient), so a second run of the same campaign would find every recipient already terminal and mail nobody", op)
	case "cancelled":
		return fmt.Errorf("campaigns.%s: campaign is cancelled", op)
	}
	return nil
}

// preflight is the refusal set shared by starting a send and scheduling one,
// and the sharing is the point: a schedule that passes a WEAKER preflight
// than a manual start is a schedule that fails in the middle of the night
// with nobody watching.
//
// Every check is a read, which is why this lives in Go rather than in a
// mutation body. It runs under the CALLER'S context throughout, so the
// template and roster it consults are the ones the caller can actually see.
//
// Returns the recipient count the send will work through.
func (w *Worker) preflight(ctx context.Context, op string, campaign Campaign) (int, Template, error) {
	return w.preflightAudience(ctx, op, campaign, false)
}

func (w *Worker) preflightAudience(ctx context.Context, op string, campaign Campaign, allowEmpty bool) (int, Template, error) {
	return w.preflightAudienceWith(ctx, op, campaign, allowEmpty, nil)
}

// preflightAudienceWith is preflightAudience for a caller that has just counted the
// audience itself: known is that count, and the audience is not counted a second
// time. Every count reads every recipient in the cluster, whatever the audience
// holds, so a caller that already has the number hands it in.
func (w *Worker) preflightAudienceWith(ctx context.Context, op string, campaign Campaign, allowEmpty bool, known *int) (int, Template, error) {
	if err := w.requireSendAuthority(ctx, campaign.AccountID); err != nil {
		return 0, Template{}, err
	}
	if reason := w.cfg.RequireUnsubscribe(); reason != "" {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %s", op, reason)
	}
	if w.resolveSender() == nil {
		return 0, Template{}, fmt.Errorf("campaigns.%s: no email sender is registered on this node, so nothing could deliver the campaign", op)
	}

	// THE IDENTITY, before anything else about the content (memql#4821).
	// Refusing at the button is the whole point of a preflight, and this is
	// the refusal an operator is most likely to hit while looking at the
	// screen: they picked a mailbox, somebody retired it, and the campaign
	// still names it. Both arms are an error here -- unlike at fire time,
	// where an unreadable identity waits -- because a caller pressing the
	// button is owed an answer now rather than a queued job that may or may
	// not resolve later.
	identity, refusal := w.resolveSendIdentity(ctx, campaign)
	if refusal.refused() {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %s", op, refusal.Reason)
	}
	if err := email.CheckSender(ctx, w.resolveSender(), identity.SendAs); err != nil {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %w", op, err)
	}

	tmpl, found, err := w.store.TemplateByID(ctx, campaign.TemplateID)
	if err != nil {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %w", op, err)
	}
	if !found {
		return 0, Template{}, fmt.Errorf("campaigns.%s: template %q is not readable", op, campaign.TemplateID)
	}
	if err := w.validateCampaignOrganization(ctx, campaign, tmpl); err != nil {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %w", op, err)
	}
	// A template about one person's own request has no unsubscribe, so no list
	// is sent it, whatever its status: publishing it would not make the send
	// legal, so this is said before "not ready" (X10).
	if tmpl.Transactional() {
		return 0, Template{}, errTransactionalTemplate
	}
	// `ready` is an operator asserting the copy is finished. Refusing a
	// draft is the cheapest guard there is against the single most
	// expensive mistake in this domain -- half-written copy delivered to
	// an entire audience, which is unrecallable.
	if tmpl.Status != "ready" {
		return 0, Template{}, fmt.Errorf("campaigns.%s: template %q is %q, not \"ready\". Mark it ready once the copy is final", op, tmpl.ID, tmpl.Status)
	}

	// A server-side COUNT, not the length of a read (memql#3460). The
	// difference is the whole issue: measuring a bounded page and calling it
	// a total is what made 5000 a ceiling, and a count query has no window
	// to be bounded by.
	var size int
	if known != nil {
		size = *known
	} else if counted, err := w.store.RosterSize(ctx, campaign.AudienceID); err != nil {
		return 0, Template{}, fmt.Errorf("campaigns.%s: %w", op, err)
	} else {
		size = counted
	}
	if size == 0 && !allowEmpty {
		return 0, Template{}, fmt.Errorf("campaigns.%s: audience %q has no recipients", op, campaign.AudienceID)
	}
	if size > w.cfg.MaxAudience {
		return 0, Template{}, fmt.Errorf(
			"campaigns.%s: audience %q has %d recipients, over the %d ceiling (MEMQL_CAMPAIGNS_MAX_AUDIENCE). "+
				"The ceiling is a deliberate refusal, not a technical bound -- the send pages through the roster, so no size is unsafe. "+
				"A send this large is more often a mis-scoped audience than an intent, and it cannot be recalled. Raise the ceiling if you mean it",
			op, campaign.AudienceID, size, w.cfg.MaxAudience)
	}
	return size, tmpl, nil
}

func (w *Worker) handlePauseSend(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return w.transition(ctx, args, "pauseCampaign", "paused")
}

func (w *Worker) handleResumeSend(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return w.transition(ctx, args, "resumeCampaign", "queued")
}

// transition flips the campaign under the caller's actor (the ownership
// check) and then the job under the engine's. The campaign write is
// FIRST here, unlike startSend: the worker treats the campaign as
// authoritative over the job, so a crash between the two self-heals on
// the next tick.
func (w *Worker) transition(ctx context.Context, args map[string]any, mutation, jobStatus string) ([]memorynodes.MemoryNode, error) {
	campaignID := memql.BareShortId(strings.TrimSpace(argString(args, "campaignId")))
	if campaignID == "" {
		return nil, fmt.Errorf("campaigns.%s: campaignId is required", mutation)
	}
	if _, found, err := w.store.CampaignByID(ctx, campaignID); err != nil {
		return nil, fmt.Errorf("campaigns.%s: %w", mutation, err)
	} else if !found {
		return nil, fmt.Errorf("campaigns.%s: campaign %q not found", mutation, campaignID)
	}
	if err := w.store.SetCampaignStatus(ctx, mutation, campaignID); err != nil {
		return nil, fmt.Errorf("campaigns.%s: %w", mutation, err)
	}
	status := jobStatus
	if err := w.store.UpdateJob(w.systemActorContext(ctx), campaignID, SendJobPatch{Status: &status}); err != nil {
		// Not fatal: the worker reconciles from the campaign row, which
		// has already been written.
		w.logger.Warn("campaigns: campaign transitioned but the send job did not", "campaign", campaignID, "error", err)
	}
	return resultNode("campaignSendTransition", map[string]any{
		"campaignId": campaignID,
		"jobStatus":  jobStatus,
	})
}

func (w *Worker) handleSuppress(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := requireAdmin(ctx, "campaigns.suppress"); err != nil {
		return nil, err
	}
	addr := argString(args, "email")
	reason := strings.TrimSpace(argString(args, "reason"))
	if reason == "" {
		reason = "manual"
	}
	if !validSuppressionReason(reason) {
		return nil, fmt.Errorf("campaigns.suppress: reason %q is not one of unsubscribed / hard_bounce / complaint / manual", reason)
	}
	digest := EmailDigest(addr)
	if digest == "" {
		return nil, fmt.Errorf("campaigns.suppress: %q is not a usable email address", redactAddress(addr))
	}
	if err := w.store.RecordSuppression(w.systemActorContext(ctx), digest, reason, EmailDomain(addr), "", argString(args, "note")); err != nil {
		return nil, fmt.Errorf("campaigns.suppress: %w", err)
	}
	// The consent event behind the operator's decision (memql#4820).
	//
	// Source "operator", and the reason is REQUIRED on this kind alone --
	// `recordConsentSuppress` declares it so, and rightly: an operator adding
	// an address to a cluster-wide list is the one consent transition with no
	// external evidence behind it. A recipient's withdrawal is self-evident
	// and a provider's bounce carries a payload; this is somebody's judgement
	// and the stream has to record what it was.
	//
	// It runs under the CALLER'S OWN actor, so the row belongs to the admin
	// who made the call. That is deliberate and it is the only honest owner
	// available: the suppression is cluster-wide and belongs to no campaign,
	// so there is no campaign owner to file it under, and a row written under
	// the engine's synthetic operator would be readable by cluster owners
	// alone -- invisible to the admin who is answerable for it.
	if err := w.store.RecordConsent(ctx, ConsentSuppress, ConsentRecord{
		EventID:     id.NewShortId(),
		EmailDigest: digest,
		Source:      "operator",
		Reason:      reason,
		OccurredAt:  w.nowUTC(),
	}); err != nil {
		// The address IS suppressed. A missing audit line is not a reason to
		// report a failed suppression -- that would invite the operator to
		// retry a write that already succeeded.
		w.logger.Warn("campaigns: suppressed an address but could not append its consent event",
			"domain", EmailDomain(addr), "reason", reason, "error", err)
	}
	return resultNode("campaignSuppression", map[string]any{
		"suppressed": true,
		"reason":     reason,
		"domain":     EmailDomain(addr),
	})
}

// handleRecordFeedback is the bounce / complaint ingestion point.
//
// # What a hard bounce does to an audience membership
//
// The decision, stated once here because it is the question the issue
// asks: a hard bounce SUPPRESSES the address cluster-wide and marks the
// recipient row `bounced`. It does NOT delete the membership.
//
// Deleting looks tidier and is wrong twice over. It destroys the audit
// trail -- an operator reviewing why their delivery rate fell finds a
// smaller audience and no explanation. And it makes the address
// RESURRECTABLE: the next CSV import re-adds it as a fresh `subscribed`
// row, and mailing a known-dead address is precisely what a reputation
// system punishes. Keeping the row means the audience's sendable count
// drops visibly and the reason is on the row; keeping the cluster
// suppression means a re-import cannot undo it, because the list is
// consulted at the point of send rather than at the point of import.
//
// A SOFT bounce does neither. It is a transient condition -- a full
// mailbox, a greylisting relay -- and suppressing on one is how a sender
// loses a real subscriber to a bad afternoon. Soft bounces are recorded
// and otherwise ignored; the per-recipient retry budget
// (MEMQL_CAMPAIGNS_MAX_ATTEMPTS) is what bounds them.
func (w *Worker) handleRecordFeedback(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := requireAdmin(ctx, "campaigns.recordFeedback"); err != nil {
		return nil, err
	}
	addr := argString(args, "email")
	kind := strings.TrimSpace(argString(args, "kind"))
	digest := EmailDigest(addr)
	if digest == "" {
		return nil, fmt.Errorf("campaigns.recordFeedback: %q is not a usable email address", redactAddress(addr))
	}

	var reason string
	switch kind {
	case "hard_bounce":
		reason = "hard_bounce"
	case "complaint":
		reason = "complaint"
	case "soft_bounce":
		// Recorded in the reply, deliberately not suppressed.
		return resultNode("campaignFeedback", map[string]any{
			"suppressed": false,
			"kind":       kind,
			"domain":     EmailDomain(addr),
			"reason":     "a soft bounce is transient; suppressing on one loses real subscribers to a temporary condition",
		})
	default:
		return nil, fmt.Errorf("campaigns.recordFeedback: kind %q is not one of hard_bounce / soft_bounce / complaint", kind)
	}

	campaignID := memql.BareShortId(strings.TrimSpace(argString(args, "campaignId")))
	if err := w.store.RecordSuppression(w.systemActorContext(ctx), digest, reason, EmailDomain(addr), campaignID, argString(args, "note")); err != nil {
		return nil, fmt.Errorf("campaigns.recordFeedback: %w", err)
	}
	return resultNode("campaignFeedback", map[string]any{
		"suppressed": true,
		"kind":       kind,
		"domain":     EmailDomain(addr),
	})
}

// --- helpers ------------------------------------------------------------

// requireAdmin gates the two cluster-wide writes.
//
// The suppression list spans every operator in the deployment, so adding
// to it is not an owner-scoped action and there is no owner tier that
// could express the gate. Admin-or-above is the tier that matches what
// the action actually is: deployment-level policy. An automated feedback
// pipeline (an ESP webhook landing on v1:platform:inboundRequest, then a
// DSL automation) reaches this by presenting an admin service-account
// credential -- the class="service_account" JWT this tree already mints --
// rather than by widening the gate.
func requireAdmin(ctx context.Context, op string) error {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return fmt.Errorf("%s: no caller identity", op)
	}
	if auth.RoleLevel(ac.Role) > auth.RoleLevel(auth.RoleAdmin) {
		return fmt.Errorf("%s: the cluster-wide suppression list may only be written by an admin or the cluster owner; caller holds %q", op, ac.Role)
	}
	return nil
}

func callerUserID(ctx context.Context) string {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return ""
	}
	return ac.UserId
}

func validSuppressionReason(reason string) bool {
	switch reason {
	case "unsubscribed", "hard_bounce", "complaint", "manual":
		return true
	}
	return false
}

// redactAddress keeps a rejected address out of an error string that will
// be logged. The domain is enough to diagnose a malformed import without
// putting a mailbox in a log line.
func redactAddress(addr string) string {
	if at := strings.LastIndex(addr, "@"); at > 0 && at < len(addr)-1 {
		return "***@" + addr[at+1:]
	}
	return "***"
}

func argString(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// plainJSON is v written as JSON with nothing escaped that JSON does not need
// escaped. encoding/json by default writes each "<", ">" and "&" of a string as
// six bytes (\u003c), a safeguard for JSON that is placed inside HTML; the
// answer of a builtin is not, and an answer that carries an email would be
// several times its size, built inside the work that made it and read again by
// everything that carries it after.
func plainJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	// Encode ends what it writes with a newline.
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// resultNode wraps a builtin reply. Synthetic in the strict sense --
// never persisted, and a `concept` string outside the
// v{major}:{domain}:{entity} grammar so nothing mistakes it for graph
// state (the integrationStatus precedent). The payload is plain JSON.
func resultNode(kind string, payload map[string]any) ([]memorynodes.MemoryNode, error) {
	body, err := plainJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("campaigns: marshal result: %w", err)
	}
	return []memorynodes.MemoryNode{{
		ID:        kind,
		Concept:   "integration:campaigns:" + kind,
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   body,
	}}, nil
}

// resultRows wraps a builtin's list reply: one node per row, keyed by the row's
// own id, under the same made-up concept resultNode uses so no row-authorization
// tier can mistake a row for stored state.
//
// The id is the key the engine files a builtin's nodes under, and the engine
// drops a node whose id is blank and keeps one of two that share an id. Either
// would take a row out of the answer without a word, so both are refused here.
// The order of rows is the order of nodes; a capability that wants it kept on the
// wire declares PreserveOrder.
func resultRows(kind string, rows []map[string]any) ([]memorynodes.MemoryNode, error) {
	nodes := make([]memorynodes.MemoryNode, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	now := time.Now().UTC()
	for _, row := range rows {
		id := str(row, "id")
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("campaigns: %s row has no id", kind)
		}
		if seen[id] {
			return nil, fmt.Errorf("campaigns: two %s rows share the id %q", kind, id)
		}
		seen[id] = true
		body, err := plainJSON(row)
		if err != nil {
			return nil, fmt.Errorf("campaigns: marshal %s row %q: %w", kind, id, err)
		}
		nodes = append(nodes, memorynodes.MemoryNode{
			ID:        id,
			Concept:   "integration:campaigns:" + kind,
			Type:      memorynodes.NodeTypeObject,
			CreatedAt: now,
			Payload:   body,
		})
	}
	return nodes, nil
}

// handlePackageEmailNotYet stands in for the four package-email builtins until
// their handlers land: it refuses, so the engine boots strictly and nothing is
// written.
func (w *Worker) handlePackageEmailNotYet(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
	return nil, errors.New("campaigns: package email is not available yet")
}

// errSeedPackageEmailClientOrigin is the package seed reached by anything but
// the package deploy. A builtin cannot carry @serverOnly (the loader refuses
// it), so, as with ingestFeedback, the handler keys on origin and the DSL
// declaration carries no @sdk.
var errSeedPackageEmailClientOrigin = errors.New("campaigns.seedPackageEmail: package email is synced by the package deploy and refuses a call from a client")

// handleSeedPackageEmail refuses a client before anything else, then refuses as
// not available yet until the seed stage lands.
func (w *Worker) handleSeedPackageEmail(ctx context.Context, args map[string]any, n int) ([]memorynodes.MemoryNode, error) {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return nil, errSeedPackageEmailClientOrigin
	}
	return w.handlePackageEmailNotYet(ctx, args, n)
}
