package calls

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"github.com/znasllc-io/memql/integrations/siteaccess"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

// plugin.go -- self-registration, and the one piece of boot work.
//
// REGISTERED ON EVERY NODE TYPE, for integrations/siteaccess's reason exactly: the six
// builtins are declared in dsl/calls/builtins.memql, which EVERY binary loads, and a
// capability present in the DSL and absent from the registry is a boot-time resolution
// failure. Gating the registration by build tag would also make whether an operator can
// mint a key depend on which replica their stream landed on. The reconciliation pass is
// placed on bff replicas by its automation's trigger (node="bff"), and a media server's
// webhook is applied on the bff that received and staged it, which a delivery never
// leaves (events.go); neither is placed by this registration.
//
// It is an INTEGRATION in the module taxonomy (module_taxonomy_test.go): it talks to a
// media server's control API, somebody else's system, through LiveKit's client.
//
// # Boot
//
// A partial or unusable media configuration REFUSES BOOT here, in the factory, and so
// does one whose credentials cannot be sealed (MEMQL_MASTER_KEY missing or malformed):
// either way the node would run with a calls capability that fails at its first use.
// No configuration is not a refusal: it is a cluster without calls, and the operator
// builtins still register and refuse with a sentence when asked; a reconciliation pass
// there finds no media server and does nothing.
//
// The bootstrap itself does not run in the factory. A factory runs before the engine
// has started, and the bootstrap reads and writes rows through it, so it waits for the
// engine to say it is ready and then runs in the background, retried a few times
// (bootstrapAtBoot). Its failure is logged, not fatal: the node still serves everything
// else, and the next boot with the same configuration finishes the work.

// pluginName is the integration's name, and so the middle of every executor the DSL
// names: integration.calls.<capability>. The registration below spells it as a
// literal, which module_taxonomy_test.go requires so the kind is decided at review.
const pluginName = "calls"

func init() {
	memql.RegisterPlugin("calls", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		// The bootstrap and every policy change take write gates on the gate pool
		// (memql#6022) and on nothing else, so the plug-in refuses first.
		if pctx.GateDB == nil {
			return nil, fmt.Errorf("calls plug-in: no GateDB in plugin context: the media bootstrap and the calls limits take write gates on the gate pool (database.Database.GateDB; a test or a tool opens one with database.NewGatePool)")
		}
		if pctx.ResolveSystemSecret == nil {
			return nil, fmt.Errorf("calls plug-in: no ResolveSystemSecret in plugin context: the key pepper and the media credentials are sealed global secrets")
		}
		cfg, present, err := MediaConfigFromEnv(os.Getenv)
		if err != nil {
			return nil, err
		}
		talkers, err := TranscriptionTalkersFromEnv(os.Getenv)
		if err != nil {
			return nil, err
		}
		integration := New(Deps{
			TranscriptionTalkers:  talkers,
			Engine:                engineAdapter{pctx.Engine},
			GateDB:                pctx.GateDB,
			BunDB:                 pctx.BunDB,
			ResolveSystemSecret:   pctx.ResolveSystemSecret,
			ResolveSystemVariable: pctx.ResolveSystemVariable,
			Logger:                pctx.Logger,
			MailSender:            mailSenderFor(pctx.Engine),
		})
		if !present {
			return integration, nil
		}
		if _, _, err := secret.Encrypt("calls: can this node seal its media credentials?"); err != nil {
			return nil, fmt.Errorf("calls plug-in: the media server's credentials are sealed under %s, and this node cannot seal: %w", secret.EnvMasterKey, err)
		}
		go integration.bootstrapAtBoot(engineReady(pctx.Engine), cfg)
		return integration, nil
	})
}

// engineAdapter narrows IntegrationEngineAccess to the one method this package uses.
// Narrow deliberately: nothing here should reach the AI provider registry or the tool
// surface.
type engineAdapter struct{ engine memql.IntegrationEngineAccess }

func (a engineAdapter) Execute(ctx context.Context, query string) (any, error) {
	return a.engine.Execute(ctx, query)
}

// StoredRoleIsOwner is the engine's read of a person's STORED role, which the speech worker
// credential's mint gate asks (worker_credential.go). An engine that cannot answer is no owner:
// the gate fails closed.
func (a engineAdapter) StoredRoleIsOwner(ctx context.Context, userID string) (bool, error) {
	if reader, ok := a.engine.(storedOwnerReader); ok {
		return reader.StoredRoleIsOwner(ctx, userID)
	}
	return false, nil
}

// RecordedAccountOfRow is the engine's own read of the account a row records, which the
// store asks for a room's site on the first save of the room's media journal. An engine
// that cannot answer it says the row records none, which marks nothing.
func (a engineAdapter) RecordedAccountOfRow(ctx context.Context, concept, id string) (string, bool, error) {
	if reader, ok := a.engine.(siteAccountReader); ok {
		return reader.RecordedAccountOfRow(ctx, concept, id)
	}
	return "", false, nil
}

// engineReady is the engine's own readiness signal, which it closes once it has
// started and can take writes; the seed materializer waits on the same channel. An
// engine that offers none (a test's) is ready now.
func engineReady(engine memql.IntegrationEngineAccess) <-chan struct{} {
	if ready, ok := engine.(interface{ Ready() <-chan struct{} }); ok {
		return ready.Ready()
	}
	now := make(chan struct{})
	close(now)
	return now
}

// Deps is what the integration is built from. Random and Now are the randomness and
// the clock, for a test to pin; nil means crypto/rand and time.Now. NewMediaBackend
// builds one media server's control API from its row and its credential, so a test
// can stand a fake in for every server; nil means LiveKit's (liveKitFor). MailSender is
// the installation's email sender for the integration's own service (mailSenderFor); nil
// means that service sends no mail, which is a test's choice, never production's.
type Deps struct {
	Engine Engine
	GateDB func() *sql.DB
	// BunDB is the capacity ledger's database (PluginContext.BunDB); nil means none.
	BunDB               func() *bun.DB
	ResolveSystemSecret func(ctx context.Context, name string) (string, error)
	// ResolveSystemVariable reads a global variable: the capacity notices' Discord mention.
	ResolveSystemVariable func(ctx context.Context, name string) (string, error)
	Logger                *slog.Logger
	Random                io.Reader
	Now                   func() time.Time
	NewMediaBackend       func(server MediaServer, credential MediaCredential) (MediaBackend, error)
	MailSender            func() email.Sender
	// TranscriptionTalkers is the speech worker's capacity in hundredths of a talker
	// (TranscriptionTalkersFromEnv); 0 is none.
	TranscriptionTalkers int
}

// integrationsByName is the engine's lookup of another integration by name, nil-safe on the
// engine (memql.MemQLEngine IntegrationByName).
type integrationsByName interface {
	IntegrationByName(name string) memql.IntegrationProvider
}

// THE PRODUCTION ENGINE IS PINNED TO THE LOOKUP (M2 of the E8 review). mailSenderFor takes the
// engine as `any` and asserts the lookup at run time, because PluginContext hands the engine
// over as memql.IntegrationEngineAccess, which does not carry it. app/plugins.go hands over the
// app's *memql.MemQLEngine, so a rename or a new signature of its IntegrationByName would make
// that assertion fail silently in production: no sender, every transcript email waiting out its
// retry window to end not_sent, with every test green (they build the plug-in on a fake engine).
// This line fails the build instead. It is the one place this package may name the engine's own
// type: the vendor gate (vendor_gate_test.go, rule 7) refuses every other naming of
// memql.MemQLEngine, and every assertion to an interface declaring a method outside its reviewed
// lists, because a value of either would reach every engine entry point.
var _ integrationsByName = (*memql.MemQLEngine)(nil)

// mailIntegration is the one integration this package looks up by name: the installation's
// email transport, which the transcripts' per-minute pass sends the copies people asked for
// through (mailSenderFor).
//
// A NAMED LOOKUP IS HELD TO AN ALLOWLIST (decision 6 of the transcripts design; I1 of the final
// engine review). IntegrationByName hands back any integration, and its capabilities run it:
// speech-to-text's transcribe, an agent's invoke, with no import to show for it. So the vendor
// gate (vendor_gate_test.go, rule 2) refuses an IntegrationByName in this package whose argument
// is not a literal or a constant naming an integration on vendorAllowedIntegrations, and refuses
// any call of an integration's Capabilities() or read of a capability's Handler.
const mailIntegration = "email"

// mailSenderFor is the installation's email sender for the integration's own service,
// resolved from the engine's registry at SEND time, as the campaigns worker (app
// campaignEmailSender), outbound and the accounts plug-in resolve theirs: on a booting node
// the registry may not hold the email integration yet, and a sender captured at boot would
// be nil for ever.
//
// WHY THE INTEGRATION'S OWN SERVICE NEEDS ONE. The HTTP surface sends invitations from a copy
// of the service carrying the transport's sender (app transport_calls_surface.go,
// WithInvitationSender), and that copy never reaches a builtin. The transcripts' per-minute
// pass (transcript_delivery.go) runs from its builtin on this service, on whichever bff
// replica holds the pass's lease, so without a sender here every requested copy would wait
// out its retry window and end not_sent. An engine that cannot name its integrations, or has
// no email integration, gives no sender: the pass then retries each copy, as it does for any
// sender that is not available.
func mailSenderFor(engine any) func() email.Sender {
	byName, _ := engine.(integrationsByName)
	return func() email.Sender {
		if byName == nil {
			return nil
		}
		mail, _ := byName.IntegrationByName(mailIntegration).(*email.Integration)
		if mail == nil {
			return nil
		}
		return mail.SenderAccess()
	}
}

// Integration is the calls capability's Go half.
type Integration struct {
	store   *Store
	gateDB  func() *sql.DB
	logger  *slog.Logger
	random  io.Reader
	clock   func() time.Time
	service *Service

	// workerPepperCache is the decoded key pepper, held once read (workerPepper).
	workerPepperMu    sync.Mutex
	workerPepperCache []byte

	// afterWorkerRead is a test seam only (nil in production): called by ResolveWorkerCredential
	// between reading a credential's row and stamping its first use, so a test can make a
	// revocation land in exactly that window (TestRevocationRacingTheFirstOpenIsNotAdmitted).
	afterWorkerRead func()

	// noticeSend is what mails a capacity notice (SetCapacityNotifier); resolveVariable reads
	// the Discord mention variable (Deps.ResolveSystemVariable). Both may be absent.
	noticeSend      notifierHolder
	resolveVariable func(ctx context.Context, name string) (string, error)
}

// New builds the integration, and the calls service over the same store, gate pool,
// pepper, clock and randomness (service.go).
func New(d Deps) *Integration {
	i := &Integration{
		store:  NewStore(d.Engine, d.ResolveSystemSecret),
		gateDB: d.GateDB,
		logger: d.Logger,
		random: d.Random,
		clock:  d.Now,

		resolveVariable: d.ResolveSystemVariable,
	}
	i.store.platformDB = d.GateDB
	i.store.ledgerDB = d.BunDB
	i.store.now = i.now
	if i.logger == nil {
		i.logger = slog.Default()
	}
	i.store.logger = i.logger
	if i.random == nil {
		i.random = rand.Reader
	}
	if i.clock == nil {
		i.clock = time.Now
	}
	media := d.NewMediaBackend
	if media == nil {
		media = liveKitFor
	}
	i.service = &Service{
		lifecycle: &lifecycleScans{},
		repair:    &repairState{},
		store:     i.store, gateDB: i.gateDB, pepper: i.pepper, random: i.random, testerCodes: siteaccess.NewGraphStore(d.Engine),
		now: i.now, media: media, logger: i.logger, guestRetirement: &guestRetirementScan{}, portraitMaintenance: &portraitMaintenanceState{},
		invitationSender: d.MailSender, talkLoad: d.TranscriptionTalkers,
	}
	return i
}

// liveKitFor is a media server's control API as LiveKit's room service, at the server's
// control address and signed with its credential.
func liveKitFor(server MediaServer, credential MediaCredential) (MediaBackend, error) {
	return NewLiveKitBackend(server.APIURL, credential.Key, credential.Secret)
}

func (i *Integration) now() time.Time { return i.clock().UTC() }

// Store is the integration's graph seam, for the later halves of the capability.
func (i *Integration) Store() *Store { return i.store }

// Service is the calls service: unlocking a key, starting, joining, queueing and
// leaving a call, booking, moving and cancelling one for later, a host's controls, the
// media server's webhooks, and the reconciliation pass. The calls route family serves it.
func (i *Integration) Service() *Service { return i.service }

// IntegrationName implements memql.IntegrationProvider.
func (i *Integration) IntegrationName() string { return pluginName }

// Capabilities implements memql.IntegrationProvider: the four operator acts
// (operator.go), the reconciliation pass the reconcileCalls automation runs
// (reconcile.go), the media server's webhooks the applyMediaEvent automation applies
// (events.go), and the transcripts' close-and-send pass and its purge mark, which only the
// deliverCallTranscripts automation runs (transcript_delivery.go), declared in
// dsl/calls/builtins.memql.
func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{Name: "reportList", Description: "Private bounded report metadata inventory.", Handler: i.handleReportList, ArgsSchema: map[string]string{"siteId": "string required", "cursor": "string optional"}},
		{Name: "reportRead", Description: "Audited private report read.", Handler: i.handleReportRead, ArgsSchema: map[string]string{"siteId": "string required", "caseId": "string required"}},
		{Name: "reportReview", Description: "Revision-bound private report review, with no sanction side effect.", Handler: i.handleReportReview, ArgsSchema: map[string]string{"siteId": "string required", "caseId": "string required", "revision": "integer required", "outcome": "string required", "note": "string required", "idempotencyKey": "string required"}},
		{Name: "processingRooms", Description: "Bounded trusted worker room discovery.", Handler: i.handleProcessingRooms, ArgsSchema: map[string]string{"siteId": "string required"}},
		{Name: "processingLease", Description: "Trusted processing lease; operator only, outside runs.", Handler: i.handleProcessingLease, ArgsSchema: map[string]string{"siteId": "string required", "roomId": "string required", "leaseId": "string optional", "reset": "boolean optional", "maxTracks": "integer required"}},
		{Name: "processingPublish", Description: "Processing result under a trusted lease; a transcribed call's accepted transcript segments are saved, every other result stays ephemeral; operator only, outside runs.", Handler: i.handleProcessingPublish, ArgsSchema: map[string]string{"siteId": "string required", "roomId": "string required", "leaseId": "string required", "revision": "integer required", "event": "object required"}},
		{
			Name:        "testKeyCreate",
			Description: "Mint a test calls key for a deployable. Returns {keyId, key}: the key once, here and nowhere else; only its digest is stored.",
			Handler:     i.handleTestKeyCreate,
			ArgsSchema: map[string]string{
				"siteId": "string (required) -- the deployable the key is for.",
				"label":  "string (optional) -- the operator's name for the key, at most 80 characters.",
			},
		},
		{
			Name:        "siteEnable",
			Description: "Turn the calls capability on or off for a deployable, as the person asking. Returns {siteId, calls}.",
			Handler:     i.handleSiteEnable,
			ArgsSchema: map[string]string{
				"siteId": "string (required) -- the deployable.",
				"on":     "boolean (required) -- true to turn calls on, false to turn them off.",
			},
		},
		{
			Name:        "policySet",
			Description: "Set any of a deployable's calls limits; a limit not named keeps its value. Durations are whole seconds. Returns the effective limits.",
			Handler:     i.handlePolicySet,
			ArgsSchema:  policySetArgsSchema(),
		},
		{
			Name:        "workerCredentialCreate",
			Description: "Mint a speech worker credential (mql_cwk_...). A person's own session holding the stored owner role, outside runs. The token is returned once and never stored.",
			Handler:     i.handleWorkerCredentialCreate,
			ArgsSchema: map[string]string{
				"label":         "string (required) -- the owner's name for the worker, 1 to 64 characters.",
				"expiresInDays": "integer (optional) -- 1 to 90; absent means 90.",
			},
		},
		{
			Name:        "workerCredentials",
			Description: "List speech worker credentials, never a token or digest. Owner only, in a person's own session.",
			Handler:     i.handleWorkerCredentials,
		},
		{
			Name:        "workerCredentialRevoke",
			Description: "Revoke a speech worker credential; the worker stops at its next call. Owner only, in a person's own session.",
			Handler:     i.handleWorkerCredentialRevoke,
			ArgsSchema:  map[string]string{"credentialId": "string (required) -- the credential to revoke."},
		},
		{
			Name:        "mediaServers",
			Description: "The active media servers rooms are placed on, one row each, never a credential or the name of the secret holding one.",
			Handler:     i.handleMediaServers,
		},
		{
			Name:        "reservationBackfill",
			Description: "Reserve the maximum cost of every upcoming configured booking that has none, where the payer's available balance covers it, soonest first. A cluster owner's act, refused inside a run. Returns {reserved, left}: the bookings the balance did not cover, left as they were.",
			Handler:     i.handleReservationBackfill,
		},
		{
			Name:        "capacityAudit",
			Description: "The daily capacity audit: give every upcoming booking and every open, admitted call that has no hold its hold, even past capacity, and report each. A cluster owner's act outside a run, and the engine's own auditCallsCapacity automation's. Returns {added}.",
			Handler:     i.handleCapacityAudit,
		},
		{
			Name:        "capacity",
			Description: "Each of the next days' peak load per dimension against the installation's capacity, under the default destination's commerce envelope. A cluster owner's read outside a run.",
			Handler:     i.handleCapacity,
			ArgsSchema:  map[string]string{"days": "integer optional -- how many UTC days from today, 1 to 90; 14 when absent."},
		},
		{
			Name:        "capacityHolds",
			Description: "The capacity holds in a window, for diagnosis: at most 500, soonest first. A cluster owner's read outside a run.",
			Handler:     i.handleCapacityHolds,
			ArgsSchema: map[string]string{
				"from": "string (required) -- RFC 3339, the start of the window.",
				"to":   "string (required) -- RFC 3339, the end of the window, at most 62 days after from.",
			},
		},
		{
			Name:        "capacityReport",
			Description: "What the capacity notices decide from: the installation's pool under the default destination's envelope, peaks now, in the near term and beyond, event counts, the speech worker's reports, credentials about to expire, the look-ahead, and how long ago each kind of notice last went. Only the notice automations, or a cluster owner outside a run.",
			Handler:     i.handleCapacityReport,
		},
		{
			Name:        "capacityNotify",
			Description: "Send one capacity notice: claim its kind under a gate, mail the named primary owner (at most 4 a day besides the monthly report) and stage the Discord post, then record it. Only the notice automations run it.",
			Handler:     i.handleCapacityNotify,
			ArgsSchema: map[string]string{
				"kind": "string (required)", "subject": "string (required)", "body": "string (required)",
				"mention": "boolean optional", "level": "integer optional -- the level a hot notice reached.",
			},
		},
		{
			Name:        "reconcile",
			Description: "One reconciliation pass over every open call: seats repaired to what the media server shows, the host-left countdown applied, expired queue entries marked. Only the engine's own reconcileCalls automation runs it.",
			Handler:     i.handleReconcile,
		},
		{
			Name:        "applyMediaEvent",
			Description: "Apply one of the media server's webhooks, staged as an inbound request, to the call it names. Only the engine's own applyMediaEvent automation runs it, and only on a delivery the calls media credential verified.",
			Handler:     i.handleApplyMediaEvent,
			ArgsSchema: map[string]string{
				"requestId": "string (required) -- the staged v1:platform:inboundRequest row's id.",
			},
		},
		{
			Name:        "transcriptsDeliver",
			Description: "One close-and-send pass over every call transcript with work left: each closed ten minutes after its call ended, each requested email sent once, one receipt per part. Only the engine's own deliverCallTranscripts automation runs it. Returns {purges: [{siteId, roomId}]}.",
			Handler:     i.handleTranscriptsDeliver,
		},
		{
			Name:        "transcriptPurged",
			Description: "Mark purged the removals of words on one call's transcript that the native purge read at the state version it answered, after it deleted their lines. Only the engine's own deliverCallTranscripts automation runs it. Returns {marked}.",
			Handler:     i.handleTranscriptPurged,
			ArgsSchema: map[string]string{
				"siteId":       "string (required) -- the call's deployable.",
				"roomId":       "string (required) -- the call's room, which is the transcript's id.",
				"stateVersion": "string (required) -- the state version callTranscriptPurge answered (RFC 3339, UTC).",
			},
		},
	}
}

// The bootstrap's retry: attempts, the first wait between them (doubling), and each
// attempt's own bound. Six attempts over about half a minute outlast a sibling
// replica holding the gate and a database that is still coming up, and stop well
// short of retrying for ever against a configuration that will not work.
const (
	bootstrapAttempts     = 6
	bootstrapFirstBackoff = time.Second
	bootstrapAttemptBound = 30 * time.Second
)

// bootstrapAtBoot runs the media bootstrap once the engine is ready, retrying a failed
// attempt with a doubling wait. Success is logged with the server it recorded and what
// it wrote, never a value; a final failure is logged as an error.
func (i *Integration) bootstrapAtBoot(ready <-chan struct{}, cfg MediaConfig) {
	<-ready
	wait := bootstrapFirstBackoff
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), bootstrapAttemptBound)
		result, err := i.Bootstrap(ctx, cfg)
		cancel()
		if err == nil {
			i.logger.Info("calls: media server ready", "component", pluginName,
				"mediaServer", result.ServerID, "server", cfg, "state", result.State,
				"created", result.ServerCreated, "updated", result.ServerUpdated, "secretsWritten", result.SecretsWritten)
			return
		}
		if attempt == bootstrapAttempts {
			i.logger.Error("calls: the media bootstrap did not complete, so no room can be placed until a node boots with this configuration again",
				"component", pluginName, "attempts", attempt, "error", err.Error())
			return
		}
		i.logger.Warn("calls: the media bootstrap failed; trying again", "component", pluginName,
			"attempt", attempt, "retryIn", wait.String(), "error", err.Error())
		time.Sleep(wait)
		wait *= 2
	}
}
