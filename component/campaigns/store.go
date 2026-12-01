package campaigns

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/num"
)

// store.go -- the engine seam.
//
// Everything the sending engine reads or writes goes through a NAMED DSL
// construct, never a hand-built query string. That is not stylistic: a
// named construct carries its `filter` (including the caller conjunct)
// and its declared row-authz binding, whereas a raw string is enforced
// only by the per-row admission gate and has no binding to inject a tier
// from. Reaching for a raw string here would quietly opt the engine's own
// reads out of the narrower of the two enforcement mechanisms.
//
// # The actor is the caller's business, not the store's
//
// Not one method here builds an actor context. Each takes the ctx it is
// given and issues the call under it, and the worker is explicit at every
// call site about WHICH identity is in scope:
//
//   - the engine's own operator identity, for the two clusterOwner-tier
//     engine concepts (send jobs, suppression);
//   - the CAMPAIGN OWNER'S identity, for everything owned (the campaign,
//     its template, its audience's recipients, the delivery ledger).
//
// Keeping that out of the store means a reader can see, at the call site,
// whose authority a given read runs under -- which is the one question
// this design turns on. A store that picked the actor itself would make
// that invisible exactly where it matters most.
//
// # The ORIGIN, unlike the actor, IS the store's business (memql#4820)
//
// The actor answers "whose rows may this touch". Internal origin answers a
// different question -- "did this call arrive over the wire" -- and the two
// are deliberately independent (component/auth/call_origin.go). Nine of this
// domain's mutations carry @serverOnly, which means the executor refuses them
// outright unless auth.OriginFromContext(ctx).IsInternal(). The refusal is
// the whole point: `startCampaign` moving a campaign to `sending` with no
// send job behind it, or `updateCampaignProgress` stamping counters for
// deliveries that never happened, is a write a caller may not perform even on
// a row they own perfectly.
//
// So there are TWO exec paths here, and the split is not decoration:
//
//	exec            the ordinary write. Reaches every mutation that is not
//	                @serverOnly, on the context it was handed.
//	execServerOnly  stamps internal origin INLINE, on the one Execute that
//	                needs it, for the nine that are -- and for platform's
//	                updateInboundRequestStatus, the one @serverOnly write
//	                this store issues outside its own domain.
//
// Stamping everything through one path would be strictly worse in both
// directions. It would mark contexts that have no business being marked, and
// it would erase the only place a reader can see WHICH writes this package
// claims are engine-initiated. The stamp is never bound to a variable and
// never returned: a marked context that flows on is how memql#2879's hole was
// reachable, where a trusted frame stamped internal and a later frame in the
// same tree ran caller-submitted source on the inherited context.
//
// A NOTE ON WHAT THE GATE CANNOT SEE. The repo's
// TestEveryGoCallerOfAServerOnlyConstructStampsInternalOrigin matches
// `mutation <name>(` inside STRING LITERALS. `SetCampaignStatus` builds its
// call from a mutationName VARIABLE, so three of the nine -- startCampaign,
// pauseCampaign, resumeCampaign -- are invisible to it. They are routed
// through execServerOnly anyway, because the runtime gate is real whether or
// not a test can see the call, and TestServerOnlyWritesStampInternalOrigin in
// this package is what pins them.

// Engine is the narrow engine surface the sending engine needs. Kept to
// query envelopes plus an explicit organization action decision. Reading
// shared campaign data does not itself authorize sending mail.
type Engine interface {
	Execute(ctx context.Context, query string) (any, error)
	OrganizationCapable(ctx context.Context, account, verb, resource string) bool
}

// Store issues the domain's named constructs.
type Store struct{ engine Engine }

// NewStore wraps an engine.
func NewStore(engine Engine) *Store { return &Store{engine: engine} }

// SendJob is one row of v1:campaigns:sendJob.
type SendJob struct {
	CreatedAt           time.Time
	TemplateSnapshot    *Template
	ID                  string
	CampaignID          string
	CampaignOwnerUserID string

	// CampaignAccountID is the client the campaign is FOR, copied off the
	// same campaign row CampaignOwnerUserID came from (epic memql#5165,
	// section J).
	//
	// Carried on the JOB rather than read per hit because the tracking path
	// cannot read the campaign row at all: that row is owner-tier, and
	// establishing the owner is the very thing being asked. Without this
	// field every tracked pixel fetch would cost a second query.
	CampaignAccountID string

	AudienceID     string
	TemplateID     string
	Status         string
	SentCount      int
	SkippedCount   int
	FailedCount    int
	RecipientCount int
	ThrottledUntil time.Time
	StartedAt      time.Time

	// ScheduledAt is the time this job was enqueued for, copied off the
	// campaign at schedule time (memql#3459). A HINT, never the authority:
	// the worker re-reads the campaign's own scheduledAt at fire time, so an
	// operator who moves the date is obeyed rather than raced by this copy.
	ScheduledAt time.Time

	// RosterCursor is where the roster walk resumes (memql#3460) -- an
	// opaque engine keyset cursor. An OPTIMIZATION only: losing it costs one
	// re-scan, because the ledger is what decides who gets mailed.
	RosterCursor string

	// RosterOutstanding records whether the pass in progress has seen
	// anything still to deal with. It is what makes completion decidable
	// without holding the whole roster in memory.
	RosterOutstanding bool
}

// Progress is the count of terminal outcomes so far. It doubles as the
// cross-replica claim key's discriminator: a batch that made progress
// changes it, so the next batch claims fresh, while a batch that made
// none re-claims the same key and is correctly blocked until the lease
// expires.
func (j SendJob) Progress() int { return j.SentCount + j.SkippedCount + j.FailedCount }

// Campaign is the subset of v1:campaigns:campaign the sender reads.
type Campaign struct {
	CreatedAt            time.Time
	TestSourceCampaignID string
	ID                   string
	OwnerUserID          string
	Name                 string
	AudienceID           string
	TemplateID           string
	FromName             string
	ReplyTo              string
	Status               string

	// ScheduledAt is THE authority on when a scheduled send fires
	// (memql#3459). The job row carries a copy for the operator to look at;
	// this is the one the worker compares against the clock.
	ScheduledAt time.Time

	// SenderIdentityID names the mailbox this campaign sends AS
	// (memql#4821). Empty is the ordinary case and means the env-configured
	// default -- which is exactly what every campaign did before identities
	// existed, so plurality is additive. The engine NEVER infers it from
	// AccountID: the app prefills the picker from the account's identities,
	// and prefill is UX while resolution is explicit (design D4).
	SenderIdentityID string

	// AccountID is the organization that owns the campaign and its sending resources.
	AccountID string

	// TrackOpens and TrackClicks decide whether the HTML part carries a
	// pixel and rewritten links (memql#4823).
	//
	// Read with a TRUE default rather than off the raw row, and that is
	// load-bearing. The concept declares @default("true"), and a concept
	// @default is never applied on insert -- so every campaign row written
	// before these fields existed, and every one written by a client that
	// omits them, carries no value at all. Reading a missing key as `false`
	// would silently turn tracking off for the whole existing corpus while
	// the schema said it was on.
	TrackOpens  bool
	TrackClicks bool
}

// SenderIdentity is a declared sending mailbox (memql#4821). No secret
// material: authentication stays the cluster's one credential, and this row
// is the operator's statement that the mailbox exists and may be used.
type SenderIdentity struct {
	ID          string
	OwnerUserID string
	Address     string
	FromName    string
	ReplyTo     string
	AccountID   string
	Status      string
	Notes       string
}

// Disabled reports whether this identity has been retired. Retiring is a
// status flip and never a delete, because past campaigns name the row and
// the reputation history is keyed on its address.
func (s SenderIdentity) Disabled() bool { return s.Status == "disabled" }

// Template is the authored content.
type Template struct {
	Name      string `json:"name"`
	AccountID string `json:"accountId"`
	ID        string `json:"id"`
	Subject   string `json:"subject"`
	TextBody  string `json:"textBody"`
	HTMLBody  string `json:"htmlBody"`
	Status    string `json:"status"`
	Revision  string `json:"revision"`
	// Purpose is "transactional" for a template about one person's own
	// request, which carries no unsubscribe and is never sent to a list;
	// "marketing", or nothing at all (every template saved before purposes
	// existed), is marketing (X10).
	Purpose string `json:"purpose,omitempty"`

	// Preheader is the hidden line an inbox shows after the subject. It is
	// already written into HTMLBody; it is kept here so a send can judge every
	// part the person sees (transactionalLinkFaults). Never written into a send job's
	// copy of the template.
	Preheader string `json:"-"`

	// ExpectsHTML says the template was written to have an HTML part: it is a
	// layout email, or custom HTML. Its HTMLBody is then empty only when it was
	// too large to send, which a draft stores without HTML. A template saved
	// before documents, and a text email written as a document, expect none and
	// are plain text by design. It is read from the stored row and never
	// written into a send job's copy of the template.
	ExpectsHTML bool `json:"-"`
}

// Recipient is one address in the audience roster.
type Recipient struct {
	JoinedAt, ConfirmedAt time.Time
	AudienceID            string
	AccountID             string
	ID                    string
	// CanonicalID is the stored `v1:campaigns:recipient:<short>` form. Kept
	// alongside the bare id because the ledger page read compares a LIST of
	// recipient ids, and the engine's relationship-canonicalizing pre-walk
	// rewrites a bare id only on a scalar comparison -- so a bare id in that
	// list would match nothing, which reads as "nobody has been mailed"
	// (memql#3460).
	CanonicalID        string
	Email              string
	DisplayName        string
	SubscriptionStatus string

	// Fields is the per-recipient merge data an import carried in
	// (memql#4822): every CSV column that was not `email` or a display name,
	// verbatim, reachable from a template as {{fields.<key>}}.
	//
	// Enumerable and nothing more. The renderer walks these keys to build a
	// replacer; it never evaluates a path, so a key that is not present
	// leaves its tag in the body as literal text rather than resolving to
	// something. That is the whole reason this is a map rather than an
	// expression context.
	Fields map[string]any
}

// LedgerEntry is the slim delivery projection the resume diff runs over.
type LedgerEntry struct {
	RecipientID   string
	Status        string
	Attempts      int
	NextAttemptAt time.Time
}

// Suppression is a row of the cluster-wide do-not-mail list.
type Suppression struct {
	Digest       string
	Reason       string
	SuppressedAt time.Time
}

// --- reads --------------------------------------------------------------

// DrainableJobs returns queued + running send jobs, oldest first.
// clusterOwner-tier: issue under the engine's operator identity.
func (s *Store) DrainableJobs(ctx context.Context) ([]SendJob, error) {
	rows, err := s.rows(ctx, "query drainableSendJobs()")
	if err != nil {
		return nil, err
	}
	jobs := make([]SendJob, 0, len(rows))
	for _, r := range rows {
		jobs = append(jobs, sendJobFromRow(r))
	}
	return jobs, nil
}

// AnyCampaignEverSent reports whether this cluster has ever put a
// campaign message in front of a recipient -- which is the same question
// as "does an unsubscribe link signed by the current secret exist in
// somebody's mailbox" (memql#3458). clusterOwner-tier: it deliberately
// spans owners, so it is issued under the engine's operator identity.
//
// The signal is sentCount, not the presence of a job: a queued job that
// never drained mailed nobody, and warning about it would train an
// operator to ignore the warning.
//
// It reads the newest recentSendJobs page rather than counting the whole
// history, and that bound is honest about what this is: a boot-time
// nudge, not an audit. A cluster whose newest 200 send jobs all delivered
// zero messages while an older one delivered some is a cluster the
// warning misses -- and the cost of that miss is one missing log line,
// not a wrong action.
func (s *Store) AnyCampaignEverSent(ctx context.Context) (bool, error) {
	rows, err := s.rows(ctx, "query recentSendJobs()")
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if integer(r, "sentCount") > 0 {
			return true, nil
		}
	}
	return false, nil
}

// JobByID re-reads one job after the claim, so the worker acts on the row
// as it stands now rather than as the scan saw it -- an operator may have
// paused the campaign in between.
func (s *Store) JobByID(ctx context.Context, sendJobID string) (SendJob, bool, error) {
	rows, err := s.rows(ctx, call("query", "sendJobById", arg{"sendJobId", sendJobID}))
	if err != nil || len(rows) == 0 {
		return SendJob{}, false, err
	}
	return sendJobFromRow(rows[0]), true, nil
}

// CampaignByID reads a campaign. OWNED tier: issue under the campaign
// owner's identity. A `false` here is not only "no such row" -- it is
// also what a wrong actor looks like, which is the correct answer for
// both.
func (s *Store) CampaignByID(ctx context.Context, campaignID string) (Campaign, bool, error) {
	rows, err := s.rows(ctx, call("query", "campaignById", arg{"campaignId", campaignID}))
	if err != nil || len(rows) == 0 {
		return Campaign{}, false, err
	}
	r := rows[0]
	return Campaign{
		CreatedAt:            templateTime(r["createdAt"]),
		TestSourceCampaignID: bare(str(r, "testSourceCampaignId")),
		ID:                   bare(str(r, "id")),
		OwnerUserID:          bare(str(r, "ownerUserId")),
		Name:                 str(r, "name"),
		AudienceID:           bare(str(r, "audienceId")),
		TemplateID:           bare(str(r, "templateId")),
		FromName:             str(r, "fromName"),
		ReplyTo:              str(r, "replyTo"),
		Status:               str(r, "status"),
		ScheduledAt:          parseTime(str(r, "scheduledAt")),

		SenderIdentityID: bare(str(r, "senderIdentityId")),
		AccountID:        bare(str(r, "accountId")),
		TrackOpens:       booleanOr(r, "trackOpens", true),
		TrackClicks:      booleanOr(r, "trackClicks", true),
	}, true, nil
}

// AudienceAccountID reads which client an audience is for, so a recipient
// added to it can carry the same tie (epic memql#5165, section J).
//
// A READ RATHER THAN A JOIN, because the stamp is what the account grant
// filters on and a filter conjunct that needs a join cannot be pushed down.
// One read per import rather than per row: the caller holds the answer for the
// whole batch.
//
// EMPTY IS A NORMAL ANSWER, not a failure -- an audience with no account tie
// is the ordinary case, and an audience the caller cannot read answers the
// same way. Both mean "stamp nothing", and the recipient row is written either
// way: an import must not fail because a tie is missing.
func (s *Store) AudienceAccountID(ctx context.Context, audienceID string) string {
	rows, err := s.rows(ctx, call("query", "audienceById", arg{"audienceId", audienceID}))
	if err != nil || len(rows) == 0 {
		return ""
	}
	return bare(str(rows[0], "accountId"))
}

// SenderIdentityByID reads one sending identity. COMPOSITE tier
// (owner-or-cluster-owner), and the send path issues it under the CAMPAIGN
// OWNER'S borrowed actor -- so an identity the owner cannot read is an
// identity the send refuses to use, which is the same answer as it not
// existing. That equivalence is deliberate: the alternative is a send path
// that can reach a mailbox declaration its own operator cannot see.
func (s *Store) SenderIdentityByID(ctx context.Context, senderIdentityID string) (SenderIdentity, bool, error) {
	rows, err := s.rows(ctx, call("query", "senderIdentityById", arg{"senderIdentityId", senderIdentityID}))
	if err != nil || len(rows) == 0 {
		return SenderIdentity{}, false, err
	}
	return toSenderIdentity(rows[0]), true, nil
}

func toSenderIdentity(r map[string]any) SenderIdentity {
	return SenderIdentity{
		ID:          bare(str(r, "id")),
		OwnerUserID: bare(str(r, "ownerUserId")),
		Address:     str(r, "address"),
		FromName:    str(r, "fromName"),
		ReplyTo:     str(r, "replyTo"),
		AccountID:   bare(str(r, "accountId")),
		// No @default is applied on insert, so an identity row written
		// without a status is ACTIVE -- the value the schema promises. The
		// alternative reading, "unknown means disabled", would refuse every
		// campaign naming an identity created through a path that omitted
		// the field, and the refusal is terminal.
		Status: strOr(r, "status", "active"),
		Notes:  str(r, "notes"),
	}
}

// AccountName resolves one account's display name. COMPOSITE tier, issued
// under the campaign owner's actor.
//
// Its ONLY caller is the {{accountName}} merge tag (design D10), and it
// returns "" rather than an error for an account that does not resolve. That
// is the tag's documented behaviour -- an untied campaign renders it empty --
// and it means a client the operator archived cannot stop a send.
func (s *Store) AccountName(ctx context.Context, accountID string) (string, error) {
	if strings.TrimSpace(accountID) == "" {
		return "", nil
	}
	rows, err := s.rows(ctx, call("query", "clientAccountById", arg{"accountId", accountID}))
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return str(rows[0], "name"), nil
}

// ScheduledJobs returns every send job still waiting for its time, oldest
// first. clusterOwner-tier: issue under the engine's operator identity.
//
// Unfiltered by due-ness on purpose (memql#3459). The row carries a COPY of
// the campaign's scheduledAt, and an operator moving the date with
// updateCampaign never touches it -- so filtering here would either fire a
// send the operator had postponed or sit on one they had brought forward.
// The worker reads them all and asks the campaign, which is affordable
// because the set is one row per pending scheduled campaign.
func (s *Store) ScheduledJobs(ctx context.Context) ([]SendJob, error) {
	rows, err := s.rows(ctx, "query scheduledSendJobs()")
	if err != nil {
		return nil, err
	}
	jobs := make([]SendJob, 0, len(rows))
	for _, r := range rows {
		jobs = append(jobs, sendJobFromRow(r))
	}
	return jobs, nil
}

// TemplateByID reads a template. OWNED tier.
func (s *Store) TemplateByID(ctx context.Context, templateID string) (Template, bool, error) {
	rows, err := s.rows(ctx, call("query", "templateById", arg{"templateId", templateID}))
	if err != nil || len(rows) == 0 {
		return Template{}, false, err
	}
	r := rows[0]
	return Template{
		Revision:  templateTime(r["createdAt"]).Format(time.RFC3339Nano),
		Name:      str(r, "name"),
		AccountID: bare(str(r, "accountId")),
		ID:        bare(str(r, "id")),
		Subject:   str(r, "subject"),
		TextBody:  str(r, "textBody"),
		HTMLBody:  str(r, "htmlBody"),
		Status:    str(r, "status"),
		Purpose:   str(r, "purpose"),
		Preheader: str(r, "preheader"),

		ExpectsHTML: templateExpectsHTML(r),
	}, true, nil
}

// Transactional says the template is about one person's own request: it has no
// unsubscribe, so nothing that sends to a list or fires from a rule may use it.
// A template with no purpose is marketing.
func (t Template) Transactional() bool {
	return t.Purpose == purposeTransactional
}

// lacksItsHTML says that the template was written to have an HTML part and has
// none: a draft too large to send. Nothing that builds a message from it should
// go on as if it were plain text.
func (t Template) lacksItsHTML() bool {
	return t.ExpectsHTML && strings.TrimSpace(t.HTMLBody) == ""
}

// templateExpectsHTML says whether a stored template was written to have an
// HTML part: a layout is named, or its document is a layout email (it has
// blocks) or custom HTML (it carries some). A template with neither is plain
// text, however it was saved.
func templateExpectsHTML(row map[string]any) bool {
	if str(row, "layoutId") != "" {
		return true
	}
	document, _ := row["document"].(map[string]any)
	if _, layout := document["blocks"]; layout {
		return true
	}
	return strings.TrimSpace(str(document, "htmlBody")) != ""
}

// RosterPage reads ONE PAGE of the audience, suppressed members included --
// a `skipped` delivery row is an outcome the operator is owed rather than a
// silence. OWNED tier.
//
// cursor is the engine's opaque keyset token from the previous page, or ""
// to start. The returned cursor is empty when the audience is exhausted,
// which is the signal the walk terminates on (memql#3460).
func (s *Store) RosterPage(ctx context.Context, audienceID, cursor string) ([]Recipient, string, error) {
	rows, next, err := s.rowsPage(ctx, cursor, call("query", "audienceRosterForSend", arg{"audienceId", audienceID}))
	if err != nil {
		return nil, "", err
	}
	out := make([]Recipient, 0, len(rows))
	for _, r := range rows {
		out = append(out, recipientFromRow(r))
	}
	return out, next, nil
}

// recipientFromRow projects one recipientFull row.
//
// Shared by the roster walk and the by-id read rather than written twice: the
// two used to be the same code path (the by-id read WAS a roster walk), and
// splitting them without sharing the projection is how one of them comes to
// carry `fields` and the other not -- which would make a merge tag resolve on
// the campaign path and render empty on the single-recipient one, with
// nothing anywhere saying why.
func recipientFromRow(r map[string]any) Recipient {
	canonical := str(r, "id")
	return Recipient{
		AccountID:  bare(str(r, "accountId")),
		AudienceID: bare(str(r, "audienceId")),
		JoinedAt:   templateTime(r["joinedAt"]), ConfirmedAt: templateTime(r["confirmedAt"]),
		ID:                 bare(canonical),
		CanonicalID:        canonical,
		Email:              str(r, "email"),
		DisplayName:        str(r, "displayName"),
		SubscriptionStatus: str(r, "subscriptionStatus"),
		Fields:             objectField(r, "fields"),
	}
}

// Roster reads the whole audience by walking every page. OWNED tier.
//
// Retained for the callers that genuinely want the set rather than a batch:
// the recipient import, which de-duplicates a whole file against the whole
// audience, and tests. A caller that wants ONE member by address does not
// belong here -- that is RecipientInAudienceByDigest (memql#6022). THE SEND PATH
// DOES NOT USE IT -- it walks RosterPage, because materializing a
// hundred-thousand-address audience once per batch is the shape memql#3460
// removed. maxRows bounds it so "the whole audience" cannot become an
// unbounded allocation in a caller that only needed one row.
func (s *Store) Roster(ctx context.Context, audienceID string) ([]Recipient, error) {
	var out []Recipient
	cursor := ""
	for {
		page, next, err := s.RosterPage(ctx, audienceID, cursor)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next == "" || len(out) >= rosterWalkCap {
			return out, nil
		}
		cursor = next
	}
}

// rosterWalkCap bounds the whole-audience read above. Deliberately far
// larger than the old 5000 ceiling and deliberately not a product limit:
// it exists so a bug in the cursor loop is a bounded allocation rather
// than an OOM.
const rosterWalkCap = 100000

// RosterSize returns how many recipients an audience holds, as a
// server-side count. OWNED tier.
//
// A count query rather than the length of a read, and that distinction is
// the memql#3460 lesson in one line: measuring a bounded page and calling it
// a total is how the 5000 ceiling came to be load-bearing.
func (s *Store) RosterSize(ctx context.Context, audienceID string) (int, error) {
	n, bounded, err := s.countValue(ctx, call("query", "audienceRosterSize", arg{"audienceId", audienceID}))
	if err != nil || !bounded {
		return n, err
	}
	// A bounded count cannot authorize a whole-audience send or capacity write.
	// Walk fresh cursor pages to an exact cardinality rather than materializing it.
	total, cursor := 0, ""
	seen := map[string]bool{}
	for {
		page, next, err := s.RosterPage(memql.ContextWithFreshRead(ctx), audienceID, cursor)
		if err != nil {
			return 0, err
		}
		total += len(page)
		if next == "" {
			return total, nil
		}
		if seen[next] {
			return 0, fmt.Errorf("audience count pagination repeated a cursor")
		}
		seen[next] = true
		cursor = next
	}

}

// count issues a `count` query and lifts the aggregate off the result.
//
// Every stats bucket that CAN go through here does. The engine marks a count
// as atLeast when its source reaches the read window; callers retain that
// completeness signal rather than treating a bounded result as exact.
// The portal counted a capped page of delivery rows client-side and
// under-reported every campaign past the bound, silently, which is what
// campaignStats replaces.
type countObservationKey struct{}
type countObservation struct{ bounded map[string]bool }

func (s *Store) count(ctx context.Context, q string) (int, error) {
	n, _, err := s.countValue(ctx, q)
	return n, err
}
func (s *Store) countValue(ctx context.Context, q string) (int, bool, error) {
	res, err := s.engine.Execute(ctx, q)
	if err != nil {
		return 0, false, fmt.Errorf("campaigns: %s: %w", firstWords(q), err)
	}
	for _, row := range memql.MaterializeRows(res) {
		if _, ok := row["count"]; ok {
			bounded, _ := row["atLeast"].(bool)
			if observation, ok := ctx.Value(countObservationKey{}).(*countObservation); ok {
				observation.bounded[q] = bounded
			}
			return integer(row, "count"), bounded, nil
		}
	}
	return 0, false, fmt.Errorf("campaigns: %s returned no count", firstWords(q))
}

// DeliveryCountByStatus is the exact number of this campaign's deliveries in
// one status. OWNED tier.
func (s *Store) DeliveryCountByStatus(ctx context.Context, campaignID, status string) (int, error) {
	return s.count(ctx, call("query", "campaignDeliveryCountByStatus",
		arg{"campaignId", campaignID}, arg{"status", status}))
}

// SkipCountByReason counts the skipped deliveries carrying any of the named
// reasons. A LIST rather than one call per reason because the skipped bucket
// is reported in three groups and three round trips beat seven.
func (s *Store) SkipCountByReason(ctx context.Context, campaignID string, reasons []string) (int, error) {
	if len(reasons) == 0 {
		return 0, nil
	}
	return s.count(ctx, call("query", "campaignSkipCountByReason",
		arg{"campaignId", campaignID}, arg{"skipReasons", reasons}))
}

// ConsentCountByKind counts this campaign's consent events of one kind --
// the bounce, complaint and one-click-withdraw figures. OWNED tier.
//
// Read from the CONSENT stream rather than from delivery rows, and that is
// not a preference: a bounce arrives after the transport accepted the
// message, so the delivery row says `sent` and correctly stays that way. It
// cannot answer this question at all.
func (s *Store) ConsentCountByKind(ctx context.Context, campaignID, kind string) (int, error) {
	return s.count(ctx, call("query", "campaignConsentCountByKind",
		arg{"campaignId", campaignID}, arg{"kind", kind}))
}

// EngagementCountByKind is the TOTAL opens or clicks -- every recorded hit,
// exact. The UNIQUE figure cannot be a count (the engine has no DISTINCT),
// which is why EngagementDeliveryRefs exists beside it.
func (s *Store) EngagementCountByKind(ctx context.Context, campaignID, kind string) (int, error) {
	return s.count(ctx, call("query", "campaignEngagementCountByKind",
		arg{"campaignId", campaignID}, arg{"kind", kind}))
}

// engagementRefsBound mirrors the `paginate` on campaignEngagementRefs.
//
// Unlike ledgerPageBound this is a real ceiling on a genuinely unbounded set
// -- engagement rows accumulate per hit, with no per-recipient collapse -- so
// reaching it is EXPECTED on a large campaign rather than evidence of drift.
// That is why the caller reports "unmeasured" instead of refusing.
const engagementRefsBound = 5000

// EngagementDeliveryRefs reads the delivery references behind a campaign's
// engagement events, for folding a UNIQUE figure in Go.
//
// The second return value reports that the read came back AT the bound. The
// caller must treat that as UNMEASURED rather than as a number: a fold over
// a truncated page produces a unique count that is lower than the truth and
// indistinguishable from a correct one, which is the same "a bounded read of
// an unbounded set is a truncation" rule LedgerFor refuses on. The difference
// in response -- report versus refuse -- is that a missing engagement figure
// costs a blank in a stats panel, while a truncated ledger re-mails people.
func (s *Store) EngagementDeliveryRefs(ctx context.Context, campaignID, kind string) ([]string, bool, error) {
	rows, err := s.rows(ctx, call("query", "campaignEngagementRefs",
		arg{"campaignId", campaignID}, arg{"kind", kind}))
	if err != nil {
		return nil, false, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if id := bare(str(r, "deliveryId")); id != "" {
			out = append(out, id)
		}
	}
	return out, len(rows) >= engagementRefsBound, nil
}

// LedgerFor reads the delivery ledger for exactly the recipients named,
// keyed by bare recipient id. THE read that makes a resumed send safe, and
// the one that keeps a batch's cost proportional to the batch rather than to
// the campaign (memql#3460). OWNED tier.
//
// canonicalIDs must be the stored canonical form -- see Recipient.CanonicalID
// for why a bare id here would silently match nothing.
func (s *Store) LedgerFor(ctx context.Context, campaignID string, canonicalIDs []string) (map[string]LedgerEntry, error) {
	if len(canonicalIDs) == 0 {
		return map[string]LedgerEntry{}, nil
	}
	rows, err := s.rows(ctx, call("query", "deliveriesForRecipients",
		arg{"campaignId", campaignID},
		arg{"recipientIds", canonicalIDs},
	))
	if err != nil {
		return nil, err
	}
	// The query's own paginate is the only thing that could truncate this
	// read, and a truncated ledger reads as "these recipients have never been
	// mailed" -- which would re-mail them. Reads collapse to one row per id,
	// so a result at or over the bound means the page size and the bound have
	// drifted apart, and refusing is the only safe answer.
	if len(rows) >= ledgerPageBound {
		return nil, fmt.Errorf(
			"campaigns: the delivery-ledger page returned %d rows, at the query's %d bound; refusing to diff a possibly-truncated ledger",
			len(rows), ledgerPageBound)
	}
	return ledgerFromRows(rows), nil
}

// ledgerPageBound mirrors the `paginate` on deliveriesForRecipients. It is
// headroom over the roster page size, not a page in its own right: the read
// returns at most one row per named recipient.
const ledgerPageBound = 1000

// Ledger reads the delivery ledger for one campaign, keyed by bare
// recipient id. THE read that makes a resumed send safe. OWNED tier.
func (s *Store) Ledger(ctx context.Context, campaignID string) (map[string]LedgerEntry, error) {
	rows, err := s.rows(ctx, call("query", "deliveryLedgerForCampaign", arg{"campaignId", campaignID}))
	if err != nil {
		return nil, err
	}
	return ledgerFromRows(rows), nil
}

// ledgerFromRows keys a ledger projection by bare recipient id.
//
// LAST WRITE WINS on a duplicate. The query sorts oldest-first and a
// re-attempt appends a new version under the SAME row id, so the later row is
// the current state. Reading the first would resume against a stale outcome
// and re-mail somebody.
func ledgerFromRows(rows []map[string]any) map[string]LedgerEntry {
	out := make(map[string]LedgerEntry, len(rows))
	for _, r := range rows {
		recipientID := bare(str(r, "recipientId"))
		if recipientID == "" {
			continue
		}
		out[recipientID] = LedgerEntry{
			RecipientID:   recipientID,
			Status:        str(r, "status"),
			Attempts:      integer(r, "attempts"),
			NextAttemptAt: parseTime(str(r, "nextAttemptAt")),
		}
	}
	return out
}

// SuppressionByDigest asks the cluster-wide list about one address.
// clusterOwner-tier: issue under the engine's operator identity, NEVER
// the campaign owner's -- no operator's authority may decide whether the
// suppression list applies to them.
func (s *Store) SuppressionByDigest(ctx context.Context, digest string) (Suppression, bool, error) {
	if digest == "" {
		return Suppression{}, false, nil
	}
	rows, err := s.rows(memql.ContextWithFreshRead(ctx), call("query", "suppressionByDigest", arg{"emailDigest", digest}))
	if err != nil || len(rows) == 0 {
		return Suppression{}, false, err
	}
	r := rows[len(rows)-1]
	return Suppression{
		Digest:       str(r, "id"),
		Reason:       str(r, "reason"),
		SuppressedAt: parseTime(str(r, "suppressedAt")),
	}, true, nil
}

// --- writes -------------------------------------------------------------

// EnqueueSend creates (or re-creates) the send job for a campaign.
// clusterOwner-tier and @serverOnly, so it is stamped with internal origin
// here: no caller writes the queue, because the drain carries a job out under
// the owner and account it names (enqueueCampaignSend's comment says why the
// tier alone is not enough, and names the three callers, each of which takes
// the owner and account off a campaign row it holds).
//
// job.Status selects between the two ways a job comes into existence
// (memql#3459): empty or "queued" for a send starting now, "scheduled" for
// one committed to a time. A scheduled job is inert -- isDrainableSendJob
// does not match it -- so writing one can never by itself mail anybody.
func (s *Store) EnqueueSend(ctx context.Context, job SendJob) error {
	args := []arg{
		{"campaignId", job.CampaignID},
		{"campaignOwnerUserId", job.CampaignOwnerUserID},
		{"audienceId", job.AudienceID},
		{"templateId", job.TemplateID},
	}
	if job.TemplateSnapshot != nil {
		data, _ := json.Marshal(job.TemplateSnapshot)
		var snapshot map[string]any
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return err
		}
		args = append(args, arg{"templateSnapshot", snapshot})
	}
	if job.CampaignAccountID != "" {
		args = append(args, arg{"campaignAccountId", job.CampaignAccountID})
	}
	if job.Status != "" {
		args = append(args, arg{"status", job.Status})
	}
	if !job.ScheduledAt.IsZero() {
		args = append(args, arg{"scheduledAt", job.ScheduledAt.UTC().Format(time.RFC3339)})
	}
	values := map[string]any{}
	for _, a := range args {
		values[a.name] = a.value
	}
	rendered, err := langparser.RenderCall("enqueueCampaignSend", values)
	if err != nil {
		return err
	}
	return s.execServerOnly(ctx, "mutation "+rendered)
}

// SendJobPatch is the set of send-job fields a caller means to change.
// Pointer-valued so "leave it alone" and "set it to zero" are different
// requests -- `updateSendJob` accepts every field it is handed, so a
// zero-valued struct would blank the counters on every progress stamp.
type SendJobPatch struct {
	VersionTime    *time.Time
	Status         *string
	RecipientCount *int
	SentCount      *int
	SkippedCount   *int
	FailedCount    *int
	LastError      *string
	StartedAt      *time.Time
	CompletedAt    *time.Time
	ThrottledUntil *time.Time

	// RosterCursor and RosterOutstanding carry the walk's position and
	// whether the current pass has seen outstanding work (memql#3460).
	RosterCursor      *string
	RosterOutstanding *bool
}

// UpdateJob stamps a patch onto a send job. clusterOwner-tier and @serverOnly,
// stamped here for EnqueueSend's reason: a caller who could write it could
// re-queue a job the drain would then resume.
func (s *Store) UpdateJob(ctx context.Context, sendJobID string, patch SendJobPatch) error {
	args := []arg{{"sendJobId", sendJobID}}
	if patch.VersionTime != nil {
		args = append(args, arg{"versionTime", patch.VersionTime.UTC().Format(time.RFC3339Nano)})
	}
	args = appendStr(args, "status", patch.Status)
	args = appendInt(args, "recipientCount", patch.RecipientCount)
	args = appendInt(args, "sentCount", patch.SentCount)
	args = appendInt(args, "skippedCount", patch.SkippedCount)
	args = appendInt(args, "failedCount", patch.FailedCount)
	args = appendStr(args, "lastError", patch.LastError)
	args = appendTime(args, "startedAt", patch.StartedAt)
	args = appendTime(args, "completedAt", patch.CompletedAt)
	args = appendTime(args, "throttledUntil", patch.ThrottledUntil)
	args = appendStr(args, "rosterCursor", patch.RosterCursor)
	args = appendBool(args, "rosterOutstanding", patch.RosterOutstanding)
	return s.execServerOnly(ctx, call("mutation", "updateSendJob", args...))
}

// Delivery is one per-recipient outcome to record.
type Delivery struct {
	VersionTime             *time.Time
	ProviderCountersPending bool
	CampaignID              string
	RecipientID             string
	Email                   string
	Status                  string
	SkipReason              string
	LastError               string
	SentAt                  time.Time
	Attempts                int
	NextAttemptAt           time.Time

	// AccountID is the client this row is for, copied from its PARENT at
	// write (epic memql#5165, section J). Denormalized rather than joined
	// because the account grant is a filter conjunct the engine ANDs into
	// every read, and a conjunct needing a join cannot be pushed down.
	//
	// EMPTY IS LEGAL and is what a row written before this field existed
	// carries. There is no backfill: such a row stays owner-only, which is
	// the honest state rather than a history pretending to have moved.
	AccountID string

	// EmailRuleID names the event rule that produced this send, when one did
	// (memql#4829). EMPTY on every ordinary campaign delivery, which is the
	// overwhelming majority -- so it is rendered only when set, like
	// SkipReason and LastError beside it.
	//
	// It exists because "which rule mailed this person" is the first question
	// anybody asks about automated mail, and the campaign id alone cannot
	// answer it: a rule's sends carry no campaign of their own. Threading it
	// as far as the builtin's reply and no further -- which is where it sat
	// until the concept gained the field -- meant the answer existed for the
	// length of one HTTP response.
	EmailRuleID string

	// RequestID, TemplateID and SenderIdentityID describe a SINGLE send (memql#6022,
	// F7), and are EMPTY on a campaign delivery, whose template and sender are its
	// campaign's. RequestID is the stable request the message was sent under, and it
	// is the ledger key of a send with no campaign: the row's id derives from
	// (RequestID, RecipientID), so each message to a person has a row of its own
	// (singleDeliveryRowID). TemplateID and SenderIdentityID say what the message
	// was and who it went out as, which the rule or journey that sent it may no
	// longer say once it has been edited. Each is rendered only when set.
	RequestID        string
	TemplateID       string
	SenderIdentityID string

	// RowConcept, RowID and RowKind say which row a message is about when the
	// person it went to has no recipient row: a pack's row for the row lane
	// (send_row.go), or the mirrored order for an order message (send_order.go).
	// Set only by the server, from the send's own options, never from a caller's
	// argument; the replay of a deferred row send is rebuilt from them. A message's
	// fields are never kept on the row. Each is rendered only when set.
	RowConcept string
	RowID      string
	RowKind    string
}

// RecordDelivery writes the ledger row. OWNED tier: issue under the
// CAMPAIGN OWNER'S identity -- that is what stamps ownerUserId from the
// actor and makes v1:campaigns:delivery's declared owner tier true
// (memql#3348).
func (s *Store) RecordDelivery(ctx context.Context, d Delivery) error {
	args := []arg{
		{"recipientId", d.RecipientID},
		{"email", d.Email},
		{"status", d.Status},
		{"attempts", d.Attempts},
	}
	if d.VersionTime != nil {
		args = append(args, arg{"versionTime", d.VersionTime.UTC().Format(time.RFC3339Nano)})
	}
	if d.ProviderCountersPending {
		args = append(args, arg{"providerCountersPending", true})
	}
	if d.CampaignID != "" {
		args = append(args, arg{"campaignId", d.CampaignID})
	}
	if d.SkipReason != "" {
		args = append(args, arg{"skipReason", d.SkipReason})
	}
	if d.EmailRuleID != "" {
		args = append(args, arg{"emailRuleId", d.EmailRuleID})
	}
	if d.RequestID != "" {
		args = append(args, arg{"requestId", d.RequestID})
	}
	if d.TemplateID != "" {
		args = append(args, arg{"templateId", d.TemplateID})
	}
	if d.SenderIdentityID != "" {
		args = append(args, arg{"senderIdentityId", d.SenderIdentityID})
	}
	if d.LastError != "" {
		args = append(args, arg{"lastError", truncateError(d.LastError)})
	}
	if !d.SentAt.IsZero() {
		args = append(args, arg{"sentAt", d.SentAt.UTC().Format(time.RFC3339)})
	}
	if !d.NextAttemptAt.IsZero() {
		args = append(args, arg{"nextAttemptAt", d.NextAttemptAt.UTC().Format(time.RFC3339)})
	}
	if d.AccountID != "" {
		args = append(args, arg{"accountId", d.AccountID})
	}
	if d.RowConcept != "" {
		args = append(args, arg{"rowConcept", d.RowConcept}, arg{"rowId", d.RowID})
	}
	if d.RowKind != "" {
		args = append(args, arg{"rowKind", d.RowKind})
	}
	return s.execServerOnly(ctx, call("mutation", "recordCampaignDelivery", args...))
}

// CampaignProgress is the counter set stamped onto the campaign row.
type CampaignProgress struct {
	VersionTime    *time.Time
	Status         *string
	RecipientCount *int
	SentCount      *int
	FailedCount    *int
	LastError      *string
	CompletedAt    *time.Time

	// SkippedCount is the number of recipients suppressed rather than
	// mailed (memql#4823).
	//
	// The worker has computed it per JOB since memql#3348 and had nowhere on
	// the campaign to put it, so the single number an operator most wants --
	// the gap between the audience and what actually left -- lived only on
	// v1:campaigns:sendJob, a clusterOwner-tier row a browser cannot read.
	// recipientCount minus sentCount minus this minus failedCount is what is
	// still outstanding, and without it that subtraction has no third term.
	SkippedCount *int
}

// UpdateCampaignProgress stamps live counters onto the campaign. OWNED
// tier: campaign owner's identity.
func (s *Store) UpdateCampaignProgress(ctx context.Context, campaignID string, p CampaignProgress) error {
	args := []arg{{"campaignId", campaignID}}
	if p.VersionTime != nil {
		args = append(args, arg{"versionTime", p.VersionTime.UTC().Format(time.RFC3339Nano)})
	}
	args = appendStr(args, "status", p.Status)
	args = appendInt(args, "recipientCount", p.RecipientCount)
	args = appendInt(args, "sentCount", p.SentCount)
	args = appendInt(args, "skippedCount", p.SkippedCount)
	args = appendInt(args, "failedCount", p.FailedCount)
	args = appendStr(args, "lastError", p.LastError)
	args = appendTime(args, "completedAt", p.CompletedAt)
	return s.execServerOnly(ctx, call("mutation", "updateCampaignProgress", args...))
}

// ScheduleCampaign commits a campaign to a time. OWNED tier: the caller's
// own identity, because this is the operator's row.
//
// Separate from SetCampaignStatus because it carries a value rather than
// only a transition -- and the value it carries is the one the drain
// worker treats as authoritative when it decides whether a send is due.
func (s *Store) ScheduleCampaign(ctx context.Context, campaignID string, at time.Time) error {
	return s.execServerOnly(ctx, call("mutation", "scheduleCampaign",
		arg{"campaignId", campaignID},
		arg{"scheduledAt", at.UTC().Format(time.RFC3339)},
	))
}

// SetCampaignStatus drives the operator-visible lifecycle transitions.
// OWNED tier.
func (s *Store) SetCampaignStatus(ctx context.Context, mutationName, campaignID string) error {
	return s.execServerOnly(ctx, call("mutation", mutationName, arg{"campaignId", campaignID}))
}

// RecordSuppression adds an address's digest to the cluster-wide list.
// clusterOwner-tier. The plaintext address never reaches the engine.
//
// A block is never weakened by a later unsubscribe (ruling 43): the row is
// overwritten in place, so an unsubscribe written over a bounce, a complaint or
// an operator's block would leave the address reading merely unsubscribed, and
// the row lane, which ignores an unsubscribe, would mail it. So an unsubscribe
// over a blocking reason writes nothing, and the row keeps its reason. A
// blocking reason over anything replaces it, as it always has.
func (s *Store) RecordSuppression(ctx context.Context, digest, reason, domain, sourceCampaignID, note string) error {
	if reason == "unsubscribed" {
		stored, found, err := s.SuppressionByDigest(ctx, digest)
		if err != nil {
			return err
		}
		if found && blocksATransactionalMessage(stored.Reason) {
			return nil
		}
	}
	args := []arg{
		{"emailDigest", digest},
		{"reason", reason},
	}
	if domain != "" {
		args = append(args, arg{"domain", domain})
	}
	if sourceCampaignID != "" {
		args = append(args, arg{"sourceCampaignId", sourceCampaignID})
	}
	if note != "" {
		args = append(args, arg{"note", note})
	}
	return s.exec(ctx, call("mutation", "recordSuppression", args...))
}

// SetRecipientSubscription converges one operator's recipient row onto
// the cluster list's verdict. OWNED tier: campaign owner's identity.
func (s *Store) SetRecipientSubscription(ctx context.Context, recipientID, status string, at time.Time) error {
	args := []arg{
		{"recipientId", recipientID},
		{"subscriptionStatus", status},
	}
	if !at.IsZero() {
		args = append(args, arg{"unsubscribedAt", at.UTC().Format(time.RFC3339)})
	}
	return s.execServerOnly(ctx, call("mutation", "setRecipientSubscription", args...))
}

// AddRecipient inserts one address into an audience. OWNED tier: issued
// under the CALLER'S own actor, which is what stamps ownerUserId.
//
// `fields` carries every CSV column that was not the address or a display
// name, verbatim (memql#4822). Keys are QUOTED in the rendered object
// literal, because a spreadsheet header is "Company Name" or "2026 spend" far
// more often than it is an identifier -- and a bare key there is a parse
// error at call time, which is the failure mode a fake-engine test suite
// cannot see (memql#3035's shape).
func (s *Store) AddRecipient(ctx context.Context, recipientID, audienceID, email, displayName, source, accountID, status string, fields map[string]string) error {
	args := []arg{
		{"recipientId", recipientID},
		{"audienceId", audienceID},
		{"email", email},
		{"subscriptionStatus", status},
	}
	if displayName != "" {
		args = append(args, arg{"displayName", displayName})
	}
	if source != "" {
		args = append(args, arg{"source", source})
	}
	if len(fields) > 0 {
		args = append(args, arg{"fields", fields})
	}
	// Copied from the parent AUDIENCE by the caller (epic memql#5165,
	// section J). The caller already holds the audience row it is adding
	// to, and a mutation body cannot join.
	if accountID != "" {
		args = append(args, arg{"accountId", accountID})
	}
	return s.execServerOnly(ctx, call("mutation", "addRecipient", args...))
}

// ConsentRecord is one append-only consent event.
type ConsentRecord struct {
	EventID     string
	EmailDigest string
	Source      string
	Reason      string
	RecipientID string
	CampaignID  string
	OccurredAt  time.Time

	// AccountID is the client this row is for, copied from its PARENT at
	// write (epic memql#5165, section J). Denormalized rather than joined
	// because the account grant is a filter conjunct the engine ANDs into
	// every read, and a conjunct needing a join cannot be pushed down.
	//
	// EMPTY IS LEGAL and is what a row written before this field existed
	// carries. There is no backfill: such a row stays owner-only, which is
	// the honest state rather than a history pretending to have moved.
	AccountID string
}

// RecordConsent appends one consent event of the given kind. OWNED tier: the
// row belongs to the CAMPAIGN'S owner, so the caller supplies that actor --
// the unsubscribe path derives it from the signed token, the feedback path
// from the send job, and the import path is already running as the owner.
//
// One method over five mutations rather than five methods, because the
// argument list is identical apart from `reason` and the kind is a value the
// caller already holds. Splitting them would mean five near-identical bodies
// whose only difference is a string literal.
func (s *Store) RecordConsent(ctx context.Context, kind string, c ConsentRecord) error {
	mutation, ok := consentMutations[kind]
	if !ok {
		return fmt.Errorf("campaigns: %q is not a consent kind", kind)
	}
	if SuppressReasonRequired(kind, c.Reason) {
		// The mutation declares reason as required, so this would be refused
		// at the engine anyway. Refusing here names the caller instead of the
		// construct, which is what the operator reading the log needs.
		return fmt.Errorf("campaigns: a %q consent event needs a reason", kind)
	}
	args := []arg{
		{"eventId", c.EventID},
		{"emailDigest", c.EmailDigest},
		{"source", c.Source},
	}
	if c.Reason != "" {
		args = append(args, arg{"reason", c.Reason})
	}
	if c.RecipientID != "" {
		args = append(args, arg{"recipientId", c.RecipientID})
	}
	if c.CampaignID != "" {
		args = append(args, arg{"campaignId", c.CampaignID})
	}
	if !c.OccurredAt.IsZero() {
		args = append(args, arg{"occurredAt", c.OccurredAt.UTC().Format(time.RFC3339)})
	}
	if c.AccountID != "" {
		args = append(args, arg{"accountId", c.AccountID})
	}
	return s.exec(ctx, call("mutation", mutation, args...))
}

// consentMutations maps a kind onto its writer. The five are separate
// mutations rather than one taking a kind argument, because each STAMPS its
// kind -- so a caller cannot write an event claiming to be something it is
// not, and the append-only stream stays trustworthy without a validation
// step.
var consentMutations = map[string]string{
	ConsentGrant:     "recordConsentGrant",
	ConsentWithdraw:  "recordConsentWithdraw",
	ConsentBounce:    "recordConsentBounce",
	ConsentComplaint: "recordConsentComplaint",
	ConsentSuppress:  "recordConsentSuppress",
}

// LibraryFileRef is what the CSV import needs off the Library: where the
// bytes are and what the row says they are.
type LibraryFileRef struct {
	FileID string
	// OwnerUserID is who the row belongs to. The import holds BlobURL to this
	// owner's own library/{owner}/ prefix before it reads a byte.
	OwnerUserID string
	Name        string
	MimeType    string
	Size        int
	BlobURL     string
	Archived    bool
}

// LibraryFileForArtifact resolves a Library artifact id to its backing file
// row. OWNED tier throughout, under the CALLER'S own actor.
//
// THE ARTIFACT ID IS NOT A CAPABILITY, and the two reads are what make that
// true. libraryArtifactById and libraryFileById both gate on
// ownerUserId==actor.userId, so a file the caller cannot read is a file this
// cannot import -- which is the same answer as it not existing. Reading the
// bytes under the engine's own identity and trusting the caller's id would be
// a read primitive for anybody's uploads.
//
// The backing file is resolved from the index row's OWN sourceConceptRef
// rather than by re-deriving createArtifact's id expression in Go: that
// coupling is the one component/sitepublish deliberately avoids, and the
// reason is the same here.
func (s *Store) LibraryFileForArtifact(ctx context.Context, artifactID string) (LibraryFileRef, string, error) {
	rows, err := s.rows(ctx, call("query", "libraryArtifactById", arg{"artifactId", artifactID}))
	if err != nil {
		return LibraryFileRef{}, "", err
	}
	if len(rows) == 0 {
		return LibraryFileRef{}, fmt.Sprintf("no Library artifact %q is visible to this caller", artifactID), nil
	}
	artifact := rows[0]
	if boolean(artifact, "archived") {
		return LibraryFileRef{}, fmt.Sprintf("artifact %q is archived", artifactID), nil
	}
	if kind := str(artifact, "kind"); kind != "file" {
		return LibraryFileRef{}, fmt.Sprintf(
			"artifact %q is a %s; only an uploaded FILE carries the bytes to import", artifactID, kind), nil
	}
	fileID, ok := libraryFileIDFromRef(str(artifact, "sourceConceptRef"))
	if !ok {
		return LibraryFileRef{}, fmt.Sprintf(
			"artifact %q names backing row %q, which is not a v1:library:file",
			artifactID, str(artifact, "sourceConceptRef")), nil
	}

	fileRows, err := s.rows(ctx, call("query", "libraryFileById", arg{"fileId", fileID}))
	if err != nil {
		return LibraryFileRef{}, "", err
	}
	if len(fileRows) == 0 {
		return LibraryFileRef{}, fmt.Sprintf(
			"artifact %q names backing file %q, which is not visible to this caller", artifactID, fileID), nil
	}
	f := fileRows[0]
	return LibraryFileRef{
		FileID:      bare(str(f, "id")),
		OwnerUserID: str(f, "ownerUserId"),
		Name:        str(f, "name"),
		MimeType:    str(f, "mimeType"),
		Size:        integer(f, "size"),
		BlobURL:     str(f, "blobUrl"),
		Archived:    boolean(f, "archived"),
	}, "", nil
}

// libraryFileIDFromRef parses `v1:library:file:<id>` into the bare id.
func libraryFileIDFromRef(ref string) (string, bool) {
	const prefix = "v1:library:file:"
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	id := strings.TrimPrefix(ref, prefix)
	return id, id != ""
}

// EngagementEvent is one recorded open or click (memql#4823).
type EngagementEvent struct {
	CampaignID string
	DeliveryID string
	Kind       string
	URL        string
	OccurredAt time.Time

	// AccountID is the client this row is for, copied from its PARENT at
	// write (epic memql#5165, section J). Denormalized rather than joined
	// because the account grant is a filter conjunct the engine ANDs into
	// every read, and a conjunct needing a join cannot be pushed down.
	//
	// EMPTY IS LEGAL and is what a row written before this field existed
	// carries. There is no backfill: such a row stays owner-only, which is
	// the honest state rather than a history pretending to have moved.
	AccountID string
}

// RecordEngagementEvent appends one open or click. OWNED tier AND
// @serverOnly, which is an unusual pair worth stating.
//
// The tier says the row belongs to the campaign's owner, so the caller must
// supply that owner's actor -- the tracking handler derives it from the
// signed token, never from the request. The @serverOnly says the mutation is
// unreachable over the wire at all, which is what stops an unauthenticated
// endpoint's shape (a mail client fetching an image) from becoming a
// client-reachable writer of somebody else's rows. Neither would be
// sufficient alone: the tier without the annotation would let any
// authenticated caller inflate their own campaign's numbers, and the
// annotation without the tier would leave the row owned by nobody.
func (s *Store) RecordEngagementEvent(ctx context.Context, e EngagementEvent) error {
	args := []arg{
		{"campaignId", e.CampaignID},
		{"deliveryId", e.DeliveryID},
		{"kind", e.Kind},
	}
	if e.URL != "" {
		args = append(args, arg{"url", e.URL})
	}
	if !e.OccurredAt.IsZero() {
		args = append(args, arg{"occurredAt", e.OccurredAt.UTC().Format(time.RFC3339)})
	}
	if e.AccountID != "" {
		args = append(args, arg{"accountId", e.AccountID})
	}
	return s.execServerOnly(ctx, call("mutation", "recordEngagementEvent", args...))
}

// RecipientByID reads ONE recipient by its own id. COMPOSITE tier.
//
// A single-row read through `recipientById`, which is what it should always
// have been. It used to walk the whole audience roster and match in Go,
// because no by-id query existed and every read on v1:campaigns:recipient was
// audience-scoped -- so a caller that held a recipient id and nothing else
// had to find the audience first. That cost the unsubscribe endpoint a
// roster walk per click, and it cost the single-recipient send a bounded
// scan across the caller's audiences that REFUSED past its bound: a correct
// answer that gets slower as an operator succeeds, and that gives up at
// exactly the point somebody has enough audiences to care.
//
// THE TIER CONJUNCT IS WHAT MAKES AN UNSCOPED BY-ID READ SAFE, and it is the
// reason this can drop the audience argument rather than merely hide it. The
// query gates on (ownerUserId==actor.userId || actor.isClusterOwner==true),
// so a recipient the caller does not own is simply NOT FOUND -- the same
// answer campaignById gives, from the same predicate. The id is not a
// capability, and passing an audience alongside it never made it one; the
// audience was a search key, not a check.
//
// `false` therefore means both "no such row" and "not yours", which is the
// correct answer for both.
func (s *Store) RecipientByID(ctx context.Context, recipientID string) (Recipient, bool, error) {
	rows, err := s.rows(ctx, call("query", "recipientById", arg{"recipientId", recipientID}))
	if err != nil || len(rows) == 0 {
		return Recipient{}, false, err
	}
	return recipientFromRow(rows[0]), true, nil
}

// RecipientsInAudienceByDigest returns the memberships of one audience that
// carry the digest of one address (EmailDigest, which addRecipient stamps on
// every recipient it writes as emailDigest), oldest first and in ANY
// subscription state. OWNED tier: organization-authorized, like every read of a
// recipient.
//
// EVERY match comes back, not the first. A mailbox can hold more than one row (a
// manual add beside an earlier row, a race), one of them can have opted out by
// hand while another has not, and a caller that looked at one row would act for
// the mailbox on the strength of the wrong one. A form refuses when ANY of them
// is not subscribed (memql#6022).
//
// The digest is a KEY, not proof: a raw write can set a digest that is not the
// digest of the row's own address, so a caller compares each row's address
// before it believes the match. MailboxMembers does.
//
// Rows that carry no digest are checked by RecipientsWithoutDigestInAudience.
// A full page returns ErrMailboxUndecidable: an opted-out duplicate may follow
// it. The page bounds the result, not the number of rows the planner examines.
//
// A digest of "" matches NOTHING and is not sent: EmailDigest answers "" for an
// address that cannot be a mailbox, and as a filter value "" would select every
// row that has no digest at all.
func (s *Store) RecipientsInAudienceByDigest(ctx context.Context, audienceID, digest string) ([]Recipient, error) {
	if digest == "" {
		return nil, nil
	}
	rows, err := s.rows(ctx, call("query", "recipientInAudienceByDigest", arg{"audienceId", audienceID}, arg{"emailDigest", digest}))
	if err != nil {
		return nil, err
	}
	// A full page can hide an opted-out duplicate. This read also runs under
	// the signup lock, so refuse an incomplete answer instead of walking more
	// pages while holding the lock.
	if len(rows) >= digestWindow {
		return nil, fmt.Errorf("%w: the mailbox filled the digest lookup's %d-row window", ErrMailboxUndecidable, digestWindow)
	}
	return recipientsFromRows(rows), nil
}

// RecipientsWithoutDigestInAudience returns ONE PAGE (digestLessWindow rows,
// oldest first) of the audience's recipients that carry no digest, in any
// subscription state. OWNED tier.
//
// Those are the rows written before the digest existed, by a replica still on
// the previous release, or by a raw write, until the digest sweep fills them in.
// A lookup by digest cannot see them. A page that is FULL proves nothing about
// the rows beyond it; MailboxMembers does not read it as "no such row".
func (s *Store) RecipientsWithoutDigestInAudience(ctx context.Context, audienceID string) ([]Recipient, error) {
	rows, err := s.rows(ctx, call("query", "recipientsWithoutDigestInAudience", arg{"audienceId", audienceID}))
	if err != nil {
		return nil, err
	}
	return recipientsFromRows(rows), nil
}

func recipientsFromRows(rows []map[string]any) []Recipient {
	out := make([]Recipient, 0, len(rows))
	for _, r := range rows {
		out = append(out, recipientFromRow(r))
	}
	return out
}

// --- plumbing -----------------------------------------------------------

type arg struct {
	name  string
	value any
}

// call renders a named-construct invocation. Every string value goes
// through langparser.QuoteString rather than %q (memql#3035): these
// values include a provider's own error text, and %q emits escapes the
// MemQL lexer refuses outright -- which would make the statement
// unparseable and silently drop the write that was recording the failure.
func call(kind, name string, args ...arg) string {
	rendered := make([]string, 0, len(args))
	for _, a := range args {
		switch v := a.value.(type) {
		case string:
			rendered = append(rendered, a.name+": "+langparser.QuoteString(v))
		case int:
			rendered = append(rendered, fmt.Sprintf("%s: %d", a.name, v))
		case bool:
			rendered = append(rendered, fmt.Sprintf("%s: %t", a.name, v))
		case []string:
			quoted := make([]string, 0, len(v))
			for _, item := range v {
				quoted = append(quoted, langparser.QuoteString(item))
			}
			rendered = append(rendered, a.name+": ["+strings.Join(quoted, ", ")+"]")
		case map[string]string:
			// An object literal, with QUOTED KEYS and a comma after every
			// pair. Both halves are load-bearing and neither is style:
			//
			//   - a spreadsheet header is "Company Name" or "2026 spend" far
			//     more often than it is an identifier, and the parser accepts
			//     a quoted key precisely so arbitrary text can be one;
			//   - without the separators the block lexes into a single
			//     identifier, the lint and the boot pass, and every call
			//     fails at render (memql#4265's shape).
			//
			// Keys are SORTED so the rendered call is reproducible, which is
			// what lets a test assert on it at all.
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			pairs := make([]string, 0, len(keys))
			for _, k := range keys {
				pairs = append(pairs, langparser.QuoteString(k)+": "+langparser.QuoteString(v[k]))
			}
			rendered = append(rendered, a.name+": {"+strings.Join(pairs, ", ")+"}")
		default:
			rendered = append(rendered, a.name+": "+langparser.QuoteString(fmt.Sprintf("%v", v)))
		}
	}
	return fmt.Sprintf("%s %s(%s)", kind, name, strings.Join(rendered, ", "))
}

func appendStr(args []arg, name string, v *string) []arg {
	if v == nil {
		return args
	}
	return append(args, arg{name, *v})
}

func appendBool(args []arg, name string, v *bool) []arg {
	if v == nil {
		return args
	}
	return append(args, arg{name, *v})
}

func appendInt(args []arg, name string, v *int) []arg {
	if v == nil {
		return args
	}
	return append(args, arg{name, *v})
}

func appendTime(args []arg, name string, v *time.Time) []arg {
	if v == nil {
		return args
	}
	if v.IsZero() {
		return append(args, arg{name, ""})
	}
	return append(args, arg{name, v.UTC().Format(time.RFC3339)})
}

func (s *Store) rows(ctx context.Context, q string) ([]map[string]any, error) {
	res, err := s.engine.Execute(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("campaigns: %s: %w", firstWords(q), err)
	}
	return memql.MaterializeRows(res), nil
}

// rowsPage issues a paginated read at the given continuation point and
// returns the rows plus the engine's next cursor (memql#3460).
//
// The cursor rides the CONTEXT rather than the query text, because that is
// the engine's own contract: `paginate` in the DSL declares a page size, and
// the continuation is a runtime value the executor lifts off the context and
// compiles into a `(createdAt, id)` keyset predicate. There is no grammar for
// it and there should not be -- a cursor spelled into a query string would be
// a caller-supplied scan position on an owned-tier read.
func (s *Store) rowsPage(ctx context.Context, cursor, q string) ([]map[string]any, string, error) {
	ctx = memql.ContextWithCursor(ctx, cursor)
	res, err := s.engine.Execute(ctx, q)
	if err != nil {
		return nil, "", fmt.Errorf("campaigns: %s: %w", firstWords(q), err)
	}
	next, err := memql.ResultPageCursor(res)
	return memql.MaterializeRows(res), next, err
}

func (s *Store) exec(ctx context.Context, q string) error {
	if _, err := s.engine.Execute(ctx, q); err != nil {
		return fmt.Errorf("campaigns: %s: %w", firstWords(q), err)
	}
	return nil
}

// execServerOnly runs one @serverOnly mutation with internal origin stamped
// INLINE, as the argument to the single Execute that needs it (memql#4820).
//
// Only @serverOnly writers come through here (serverOnlyWrites in
// server_only_origin_test.go pins each one this store issues, the send queue's
// enqueueCampaignSend and updateSendJob among them), plus platform's
// updateInboundRequestStatus, which the feedback ingester stamps on a row it
// has just worked (feedback_ingest.go, SetInboundStatus). The stamp is what the
// engine's gate looks for, so without it the call does not degrade -- it fails
// every time, on every cluster, with `function X is server-only and cannot be
// called by a client` and a WARN nobody reads. That is the failure mode this
// exists to prevent, and it is why the routing is per-mutation rather than a
// blanket applied to `exec`.
//
// The actor still comes from the caller's ctx, untouched. Origin and identity
// answer different questions and this function only answers one of them: a
// delivery row written through here is still owned by whoever the ctx says,
// which for the drain worker is the campaign's owner and for nobody is a
// widening.
func (s *Store) execServerOnly(ctx context.Context, q string) error {
	if _, err := s.engine.Execute(auth.ContextWithInternalOrigin(ctx), q); err != nil {
		return fmt.Errorf("campaigns: %s: %w", firstWords(q), err)
	}
	return nil
}

// firstWords names the construct in an error without echoing its
// arguments, which can carry a recipient's address.
func firstWords(q string) string {
	if i := strings.IndexByte(q, '('); i > 0 {
		return q[:i]
	}
	return q
}

func sendJobFromRow(r map[string]any) SendJob {
	return SendJob{
		CreatedAt:           templateTime(r["createdAt"]),
		TemplateSnapshot:    templateSnapshot(r["templateSnapshot"]),
		ID:                  bare(str(r, "id")),
		CampaignID:          bare(str(r, "campaignId")),
		CampaignOwnerUserID: bare(str(r, "campaignOwnerUserId")),
		CampaignAccountID:   bare(str(r, "campaignAccountId")),
		AudienceID:          bare(str(r, "audienceId")),
		TemplateID:          bare(str(r, "templateId")),
		Status:              str(r, "status"),
		SentCount:           integer(r, "sentCount"),
		SkippedCount:        integer(r, "skippedCount"),
		FailedCount:         integer(r, "failedCount"),
		RecipientCount:      integer(r, "recipientCount"),
		ThrottledUntil:      parseTime(str(r, "throttledUntil")),
		StartedAt:           parseTime(str(r, "startedAt")),
		ScheduledAt:         parseTime(str(r, "scheduledAt")),
		RosterCursor:        str(r, "rosterCursor"),
		RosterOutstanding:   boolean(r, "rosterOutstanding"),
	}
}

func boolean(m map[string]any, key string) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}

// booleanOr reads a boolean that has a NON-FALSE default, which `boolean`
// structurally cannot express.
//
// A concept-level @default is never applied on insert (authoring rules), so a
// field declared @default("true") is simply ABSENT from every row written
// before it existed and from every write that omits it. `boolean` collapses
// absent and false into one answer, and for trackOpens / trackClicks the two
// are opposite: absent means the documented default (on), false means an
// operator turned it off. Reading absent as false would silently disable
// tracking across the whole existing corpus while the schema still said it
// was enabled -- the memql#4823 shape of "a declared default nothing writes".
func booleanOr(m map[string]any, key string, fallback bool) bool {
	v, present := m[key]
	if !present || v == nil {
		return fallback
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.TrimSpace(strings.ToLower(t)) {
		case "true":
			return true
		case "false":
			return false
		default:
			return fallback
		}
	default:
		return fallback
	}
}

// objectField reads a nested object off a row.
//
// Returns nil for anything that is not a map, INCLUDING a JSON-ish shape the
// engine handed back some other way -- there is deliberately no re-parsing
// here. The one consumer is the merge-tag replacer, and a field it cannot
// enumerate simply contributes no tags, which leaves them literal in the body
// and reported by the test send. Guessing at a decode would be the one way to
// resolve a tag to the wrong value silently.
func objectField(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

// strOr is the string twin of booleanOr, for a field whose absence means a
// value other than the empty string.
func strOr(m map[string]any, key, fallback string) string {
	if v := strings.TrimSpace(str(m, key)); v != "" {
		return v
	}
	return fallback
}

// bare normalizes a stored canonical id to the short form.
//
// Every id field on these concepts is an @relationship, so the engine
// canonicalizes it at insert and hands it back as `v1:ns:concept:short`.
// A named query argument is the BARE-ids contract
// (docs/public/concepts/identifiers.md), and an impersonated actor's
// userId has to be the same shape the JWT subject would have been -- so
// the conversion happens once, here, on the way out of a row.
func bare(v string) string { return memql.BareShortId(v) }

func str(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// integer reads a campaign row's numeric field.
//
// SATURATES out of range (memql#4779). Every value read through here is a
// count or a rate -- sentCount, attempts, ratePerMinute, the deliverability
// tallies -- and two of the readings depend on the order: `sentCount > 0` is
// the guard that stops a campaign being sent twice, and a wrapped negative
// would answer "nothing sent yet".
func integer(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return num.ClampInt64(v)
	case float64:
		return num.ClampFloat64(v)
	case string:
		var n int
		_, _ = fmt.Sscanf(v, "%d", &n)
		return n
	default:
		return 0
	}
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// lastErrorCap bounds a persisted error, mirroring the outbound worker's.
const lastErrorCap = 4096

// truncateError renders an error for storage: NUL-free, then capped.
// The NUL substitution is not optional -- PostgreSQL's jsonb cannot
// represent U+0000, so a single such byte from a remote server makes the
// insert fail, and the write that fails is the one recording the failure
// (the memql#3035 shape, reached through Postgres instead of the lexer).
func truncateError(msg string) string {
	msg = strings.ReplaceAll(msg, "\x00", "�")
	if len(msg) > lastErrorCap {
		msg = msg[:lastErrorCap]
	}
	return msg
}

// sortedRecipientIDs is a deterministic iteration helper for tests and
// logs; map order would make a batch's composition unreproducible.
func sortedRecipientIDs(m map[string]LedgerEntry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- reputation + warming (memql#3462) ----------------------------------

// ReputationWindow is one (identity, domain, day, node) counter row.
type ReputationWindow struct {
	SendingIdentity string
	Domain          string
	WindowStart     string
	NodeID          string
	Accepted        int
	HardBounce      int
	SoftBounce      int
	Complaint       int
}

// WarmupState is the ramp's persisted position.
type WarmupState struct {
	Step          int
	RatePerMinute int
	Decision      string
	Reason        string
	EvaluatedAt   time.Time
	StepEnteredAt time.Time
	// AcceptedAtStepStart is the deployment-wide accepted total as it stood
	// when the current step began. Stored as a WATERMARK rather than as a
	// running per-step counter because the counters themselves live in
	// per-replica rows: subtracting a watermark from the current total gives
	// the step's volume without any replica having to know what the others
	// sent.
	AcceptedAtStepStart int
}

// ReputationSince reads every counter row from a UTC day onward.
// clusterOwner-tier.
func (s *Store) ReputationSince(ctx context.Context, since string) ([]ReputationWindow, error) {
	rows, err := s.rows(ctx, call("query", "reputationWindowsSince", arg{"since", since}))
	if err != nil {
		return nil, err
	}
	out := make([]ReputationWindow, 0, len(rows))
	for _, r := range rows {
		out = append(out, ReputationWindow{
			SendingIdentity: str(r, "sendingIdentity"),
			Domain:          str(r, "domain"),
			WindowStart:     str(r, "windowStart"),
			NodeID:          str(r, "nodeId"),
			Accepted:        integer(r, "accepted"),
			HardBounce:      integer(r, "hardBounce"),
			SoftBounce:      integer(r, "softBounce"),
			Complaint:       integer(r, "complaint"),
		})
	}
	return out, nil
}

// ReputationForBucket reads what THIS node already wrote for one bucket, so
// a restart mid-day seeds from it instead of clobbering it with a total that
// began again at zero.
func (s *Store) ReputationForBucket(ctx context.Context, key reputationKey, nodeID string) (reputationCounts, error) {
	rows, err := s.ReputationSince(ctx, key.day)
	if err != nil {
		return reputationCounts{}, err
	}
	for _, r := range rows {
		if r.WindowStart == key.day && r.Domain == key.domain && r.NodeID == nodeID && r.SendingIdentity == key.identity {
			return reputationCounts{
				accepted:   r.Accepted,
				hardBounce: r.HardBounce,
				softBounce: r.SoftBounce,
				complaint:  r.Complaint,
			}, nil
		}
	}
	return reputationCounts{}, nil
}

// RecordReputationWindow writes this node's running total for one bucket.
// clusterOwner-tier. Absolute values -- see the mutation's doc for why that
// is the concurrency design rather than a shortcut.
func (s *Store) RecordReputationWindow(ctx context.Context, key reputationKey, nodeID string, counts reputationCounts) error {
	return s.exec(ctx, call("mutation", "recordReputationWindow",
		arg{"sendingIdentity", key.identity},
		arg{"domain", key.domain},
		arg{"windowStart", key.day},
		arg{"nodeId", nodeID},
		arg{"accepted", counts.accepted},
		arg{"hardBounce", counts.hardBounce},
		arg{"softBounce", counts.softBounce},
		arg{"complaint", counts.complaint},
	))
}

// WarmupState reads the ramp's position for one sending identity.
// clusterOwner-tier.
func (s *Store) WarmupState(ctx context.Context, identity string) (WarmupState, bool, error) {
	rows, err := s.rows(ctx, call("query", "warmupStateForIdentity", arg{"sendingIdentity", identity}))
	if err != nil || len(rows) == 0 {
		return WarmupState{}, false, err
	}
	r := rows[len(rows)-1]
	return WarmupState{
		Step:                integer(r, "step"),
		RatePerMinute:       integer(r, "ratePerMinute"),
		Decision:            str(r, "decision"),
		Reason:              str(r, "reason"),
		EvaluatedAt:         parseTime(str(r, "evaluatedAt")),
		StepEnteredAt:       parseTime(str(r, "stepEnteredAt")),
		AcceptedAtStepStart: integer(r, "acceptedInStep"),
	}, true, nil
}

// RecordWarmupState persists a ramp decision. clusterOwner-tier.
func (s *Store) RecordWarmupState(ctx context.Context, identity string, d warmupDecision) error {
	return s.exec(ctx, call("mutation", "recordWarmupState",
		arg{"sendingIdentity", identity},
		arg{"step", d.Step},
		arg{"ratePerMinute", d.RatePerMinute},
		arg{"decision", d.Decision},
		arg{"reason", d.Reason},
		arg{"evaluatedAt", time.Now().UTC().Format(time.RFC3339)},
		arg{"stepEnteredAt", d.StepEnteredAt.UTC().Format(time.RFC3339)},
		arg{"acceptedInStep", d.AcceptedInStep},
	))
}

// A missing snapshot is a job queued before versioned authoring. New jobs
// always capture the exact ready copy their preflight inspected.
func templateSnapshot(value any) *Template {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return &Template{}
	}
	var snapshot Template
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return &Template{}
	}
	return &snapshot
}

type Audience struct{ ID, AccountID, Name, Status, Confirmation string }

func (s *Store) AudienceByID(ctx context.Context, id string) (Audience, bool, error) {
	rows, err := s.rows(ctx, call("query", "audienceById", arg{"audienceId", bare(id)}))
	if err != nil || len(rows) == 0 {
		return Audience{}, false, err
	}
	r := rows[0]
	return Audience{ID: bare(str(r, "id")), AccountID: bare(str(r, "accountId")), Name: str(r, "name"), Status: str(r, "status"), Confirmation: str(r, "confirmation")}, true, nil
}
func (s *Store) ConfirmRecipient(ctx context.Context, id string, at time.Time) error {
	return s.execServerOnly(ctx, call("mutation", "confirmRecipientSubscription", arg{"recipientId", bare(id)}, arg{"confirmedAt", at.UTC().Format(time.RFC3339Nano)}))
}

// RejoinRecipient starts a new membership after an explicit renewed opt-in.
// Its caller holds the shared recipient and mailbox gates and has checked consent.
func (s *Store) RejoinRecipient(ctx context.Context, id, status string, at time.Time) error {
	if status != "pending" && status != "subscribed" {
		return fmt.Errorf("invalid renewed subscription status")
	}
	confirmed := ""
	if status == "subscribed" {
		confirmed = at.UTC().Format(time.RFC3339Nano)
	}
	return s.execServerOnly(ctx, call("mutation", "restartRecipientMembership", arg{"recipientId", bare(id)}, arg{"subscriptionStatus", status}, arg{"joinedAt", at.UTC().Format(time.RFC3339Nano)}, arg{"confirmedAt", confirmed}))
}
