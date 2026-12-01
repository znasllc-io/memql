package campaigns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/integrations/email"
)

// worker.go -- the drain loop.
//
// # The two identities, and why the engine needs no bypass
//
// A send touches rows belonging to somebody else, and there are exactly
// two ways to build such a thing: give the engine an authority that
// out-ranks the owner tier, or have it BORROW the owner's authority. This
// takes the second, and every read and write below is explicit about
// which context it runs under:
//
//	systemCtx  the engine's own operator identity. Reaches ONLY the two
//	           clusterOwner-tier engine concepts: the send-job queue and
//	           the suppression list. Both are engine bookkeeping; neither
//	           carries a recipient's address.
//	ownerCtx   the campaign owner's identity, built from the job row's
//	           campaignOwnerUserId -- which was itself copied off a
//	           campaign row the STARTING CALLER had already read under
//	           their own actor -- and marked as the campaign's own work
//	           for the account the job records (ownerActorContext).
//	           Reaches the campaign, its template, its audience and its
//	           delivery ledger, with the owner's authority and the one
//	           account the work is for.
//
// The consequence worth stating: no code path here can read or write a
// row that neither the campaign's owner nor the account the campaign
// belongs to could. The owner tier is not weakened by the existence of a
// sender, and `ownerUserId` on a delivery row is stamped from
// `actor.userId` like every other write in the domain -- which is what took
// v1:campaigns:delivery off the owner-stamping gate's exemption list
// (memql#3348). The mark is there because nothing changes a row's owner:
// a campaign can name a primary person its client account has since
// removed, and judged as that person alone the client boundary would refuse
// the account's own campaign (ownerActorContext says who passes which
// account).
//
// # Suppression outranks the audience, and the ORDER is the mechanism
//
// processRecipient checks the cluster suppression list BEFORE it looks at
// the recipient row's own subscriptionStatus. That ordering is the whole
// of "outranks every audience": a re-imported address whose recipient row
// says `subscribed` is still skipped, because the list is checked at the
// point of send rather than at the point the audience was built. Checking
// only at build time is the bug this ordering exists to prevent -- an
// audience assembled last month cannot know about last week's unsubscribe.
//
// # Idempotency is the ledger, not a flag
//
// The batch is "roster members with no delivery row, plus rows still
// `pending` whose retry is due". A recipient that reached `sent`,
// `skipped` or terminal `failed` is simply not in it. So a resumed send,
// a restarted process, and a claim lost to a dead replica all converge on
// the same behaviour without anything having to remember what it did.

const (
	// WorkerComponent is the Dependency ComponentName.
	WorkerComponent = common.ComponentName("campaigns.worker")

	// sendClaimName is the cross-replica claim namespace. Rows land in
	// the same automation_execution_claims ledger the automation cluster
	// guard uses, under a distinct name.
	sendClaimName = "campaignSend"

	// systemCampaignsActor is the engine's own operator identity for the
	// two clusterOwner-tier engine concepts. It is a synthetic cluster
	// owner, and the scope of that power is bounded by what this file
	// asks it for: two named queries and two named mutations, all over
	// v1:campaigns:sendJob and v1:campaigns:suppression. Every read that
	// touches a recipient runs under the owner instead.
	systemCampaignsActor = "system:campaigns"

	// Backoff for a retryable per-recipient failure: base 60s, factor 4,
	// cap 1h, +-20% jitter. Slower at the base than the outbound worker's
	// 30s because a marketing message has no latency requirement and a
	// tight retry against a struggling provider is what turns a soft
	// failure into a throttle.
	backoffBase   = 60 * time.Second
	backoffFactor = 4
	backoffCap    = time.Hour
)

// newsletterGateWait is how long the newsletter's gate waits for its locks, in
// total; zero is memql's default (6 s, under pgdriver's 10 s read deadline). A
// variable only so a test can shorten it.
var newsletterGateWait time.Duration

// The lock keys of the campaigns domain. Every replica must derive the same text
// for the same thing, so each prefix is written once, here.
const (
	newsletterLockPrefix     = "campaign-newsletter:"
	singleSendLockPrefix     = "campaign-single-send:"
	progressLockPrefix       = "campaign-progress:"
	providerLedgerLockPrefix = "campaign-provider-ledger:"
)

// newsletterLock is the key of one of the newsletter's locks: "site" for a
// storefront, "audience" for the audience its forms feed.
func newsletterLock(kind, id string) string { return newsletterLockPrefix + kind + ":" + id }

// singleSendLock is the key of one single send's receipt.
func singleSendLock(receiptID string) string { return singleSendLockPrefix + receiptID }

func campaignProgressLock(campaignID string) string { return progressLockPrefix + bare(campaignID) }
func providerLedgerLock(campaignID string) string   { return providerLedgerLockPrefix + bare(campaignID) }

// gateBusyRetry is how long a job waits, when a send found a lock busy, before the
// next batch tries again.
const gateBusyRetry = 15 * time.Second

// gateHold is an open write gate: the transaction holding the newsletter's locks.
// The holder gives them up when it is done, and can ask whether they are still
// held (memql.GateHold) before it writes what they exist to protect.
type gateHold interface {
	Release()
	Verify(context.Context) error
}

// ExecutionClaimer is the cross-replica claim gate (the automations
// ClusterExecutionGuard satisfies it). Nil leaves a single-replica
// deployment correct -- the poll is the only driver -- but MUST be wired
// in the mesh. The drain lease (drain_lease.go) leaves one replica draining
// at a time, yet a handover can overlap the old holder's last pass with the
// new holder's first; without the claim those two drain the same campaign
// concurrently and the only thing standing between that and a duplicate
// message is the ledger read, which they would both do before either
// wrote.
type ExecutionClaimer interface {
	ClaimWithTTL(ctx context.Context, name, dedupKey string, ttl time.Duration) bool
}

// CompositionGoal is what an email composition's goal is opened with: the
// person it runs for (its owner, on whose machine it runs), the organization and
// the template it writes, and the statement a person sees it as in Nexus.
type CompositionGoal struct{ OwnerUserID, AccountID, TemplateID, Statement string }

// GoalStarter opens the goal of an email composition (compose_start.go): the
// composeEmailRun template, on route:apps at level strong and requested via
// email, owned by g.OwnerUserID, with the template as its input. It answers the
// goal's id; the goal's run starts on its own.
type GoalStarter interface {
	StartComposition(ctx context.Context, g CompositionGoal) (goalID string, err error)
}

// GoalCanceller asks a composition's goal to stop, as the caller: the work
// runtime's own cancel, the one the cancelGoal builtin makes.
type GoalCanceller interface {
	CancelGoal(ctx context.Context, goalID, reason string) error
}

// AppReachability says whether a person has an app a call can reach right now:
// a signed-in app on one of their machines.
type AppReachability interface {
	HasReachableApp(ctx context.Context, userID string) (bool, error)
}

// Worker drains v1:campaigns:sendJob rows.
type Worker struct {
	testGate     func(context.Context, string) (func(), error)
	templateGate func(context.Context, string) (func(), error)
	layoutGate   func(context.Context, string) (func(), error)
	brandGate    func(context.Context, string) (func(), error)
	// singleSendGate holds the receipt lock and verifies ownership before an attempt.
	singleSendGate func(context.Context, string) (gateHold, error)
	// journeyGate takes an automation's one lock, journeyLock: the same name every
	// step's send takes with its others through newsletterGate.
	journeyGate        func(context.Context, string) (gateHold, error)
	progressGate       func(context.Context, string) (gateHold, error)
	providerLedgerGate func(context.Context, string) (gateHold, error)
	seriesGate         func(context.Context, string) (func(), error)
	// newsletterGate takes the locks for the keys it is given -- full keys, from
	// newsletterLock and singleSendLock -- in the order given, in ONE transaction on
	// ONE connection of the gate pool (memql.AcquireGateHold). A flow that needs
	// several names them together instead of taking them one inside another.
	newsletterGate func(context.Context, ...string) (gateHold, error)
	store          *Store
	claimer        ExecutionClaimer
	resolve        func() email.Sender
	logger         *slog.Logger
	cfg            Config
	limiter        *rateLimiter
	now            func() time.Time
	sendHook       func(ctx context.Context, sender email.Sender, msg email.Message, as email.SendAs) error

	// Object storage for the CSV import (memql#4822), resolved LAZILY and
	// once. The worker is constructed on every node type and receives no
	// blob client, so an eager resolution would either build an Azure client
	// on nodes that never import or fail construction on a cluster with no
	// blob storage -- which is why unconfigured storage is a per-call
	// refusal rather than a boot failure.
	//
	// EVERY FIELD HERE IS NIL-TOLERANT, deliberately: newTestWorker builds a
	// Worker by struct literal, so a field that had to be set there would
	// panic seventeen tests that have nothing to do with importing.
	// newBlobReader nil means defaultBlobReader.
	newBlobReader func(ctx context.Context) (blobReader, string, error)
	blobOnce      sync.Once
	blob          blobReader
	blobContainer string
	blobErr       error

	// reputation accumulates the per-domain counters this replica observes
	// (memql#3462), flushed once per pass of the loop, whether or not this
	// node holds the drain lease (drain_lease.go).
	reputation *reputationCollector
	// warmupEvaluatedAt bounds how often the ramp re-reads the evidence.
	// Guarded by mu.
	warmupEvaluatedAt time.Time
	// activeIdentities is every sending identity this process has actually
	// mailed as (memql#4821). The warming ramp evaluates one state row per
	// entry, so a deployment sending from three mailboxes ramps three
	// ladders instead of one -- which is what warmupStateForIdentity's name
	// promised while there was only ever one member. Guarded by mu; nil
	// until the first send, and the ramp seeds the configured default so a
	// deployment that has sent nothing still has a ladder to start.
	activeIdentities map[string]bool

	// digestSweep is the sweep of recipients written without an address digest
	// (digest_sweep.go), installed by the application before Start. Nil means the
	// worker never sweeps. digestSweepFirst and digestSweepEvery are the schedule;
	// zero means the defaults, and only a test sets them. sweepDoneCh is closed
	// when the sweep goroutine has returned; nil when none was started.
	digestSweep      RecipientDigestSweep
	digestSweepFirst time.Duration
	digestSweepEvery time.Duration
	sweepDoneCh      chan struct{}

	// materialFiler files an email composition's material in its owner's
	// Library for the composer's session (compose_run.go), installed by the
	// application where object storage is resolved. Nil means this node cannot
	// run a composition that has files. Guarded by mu.
	materialFiler MaterialFiler

	// goalStarter, goalCanceller and appReach are what starting, cancelling
	// and retrying an email composition take from the work runtime and the app
	// doors (compose_start.go), installed by the application on every node
	// (SetCompositionGoals). Nil means this node refuses that part by name.
	// Guarded by mu.
	goalStarter   GoalStarter
	goalCanceller GoalCanceller
	appReach      AppReachability

	// drainGate is the cluster lease a pass drains under (drain_lease.go),
	// installed by the application; nil means this process drains on every
	// pass. Guarded by mu. drainLeaseSeen is what the last pass found, so a
	// change of holder is logged once.
	drainGate      func() bool
	drainLeaseSeen atomic.Bool

	cancel      context.CancelFunc
	running     atomic.Bool
	startOnce   sync.Once
	stopOnce    sync.Once
	readyCh     chan struct{}
	doneCh      chan struct{}
	mu          sync.Mutex
	sentTotal   atomic.Int64
	skipTotal   atomic.Int64
	failedTotal atomic.Int64
}

// NewWorker constructs the drain worker. resolveSender is called at send
// time rather than at construction, mirroring the outbound email
// transport: on a booting node the plug-in registry may not be populated
// yet, and a sender captured at wiring time would be nil forever.
//
// gateDB resolves the pool the worker's write gates run on
// (database.Database.GateDB, memql#6022): connections used for nothing else,
// never the request pool the engine works on. Without one every gate refuses,
// saying which wiring is missing.
func NewWorker(engine Engine, claimer ExecutionClaimer, resolveSender func() email.Sender, logger *slog.Logger, gateDB ...func() *sql.DB) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	cfg := LoadConfig()
	var resolve func() *sql.DB
	if len(gateDB) > 0 {
		resolve = gateDB[0]
	}
	// gates resolves the gate pool or says which wiring is missing.
	gates := func() (*sql.DB, error) {
		return memql.ResolveWriteGatePool(resolve, "campaigns", "pass database.Database.GateDB to campaigns.NewWorker (a test or a tool opens one with database.NewGatePool)")
	}
	gate := func(ctx context.Context, key string) (func(), error) {
		db, err := gates()
		if err != nil {
			return nil, err
		}
		return memql.AcquireWriteGate(ctx, db, key)
	}
	return &Worker{
		testGate: func(ctx context.Context, key string) (func(), error) {
			return gate(ctx, "campaign-test:"+key)
		},
		newsletterGate: func(ctx context.Context, keys ...string) (gateHold, error) {
			db, err := gates()
			if err != nil {
				return nil, err
			}
			hold, err := memql.AcquireGateHold(ctx, db, newsletterGateWait, keys...)
			if err != nil {
				return nil, err
			}
			return hold, nil
		},
		providerLedgerGate: func(ctx context.Context, key string) (gateHold, error) {
			db, err := gates()
			if err != nil {
				return nil, err
			}
			return memql.AcquireGateHold(ctx, db, 0, providerLedgerLock(key))
		},
		progressGate: func(ctx context.Context, key string) (gateHold, error) {
			db, err := gates()
			if err != nil {
				return nil, err
			}
			return memql.AcquireGateHold(ctx, db, 0, campaignProgressLock(key))
		},
		journeyGate: func(ctx context.Context, key string) (gateHold, error) {
			db, err := gates()
			if err != nil {
				return nil, err
			}
			return memql.AcquireGateHold(ctx, db, newsletterGateWait, key)
		},
		seriesGate: func(ctx context.Context, key string) (func(), error) {
			return gate(ctx, "campaign-series:"+key)
		},
		singleSendGate: func(ctx context.Context, key string) (gateHold, error) {
			db, err := gates()
			if err != nil {
				return nil, err
			}
			hold, err := memql.AcquireGateHold(ctx, db, 0, singleSendLock(key))
			if err != nil {
				return nil, err
			}
			return hold, nil
		},
		templateGate: func(ctx context.Context, key string) (func(), error) {
			return gate(ctx, "campaign-template:"+key)
		},
		layoutGate: func(ctx context.Context, key string) (func(), error) {
			return gate(ctx, "campaign-layout:"+key)
		},
		// Keyed by the organization: it has one kit.
		brandGate: func(ctx context.Context, key string) (func(), error) {
			return gate(ctx, "campaign-brand:"+key)
		},
		store:      NewStore(engine),
		claimer:    claimer,
		resolve:    resolveSender,
		logger:     logger.With("component", string(WorkerComponent)),
		cfg:        cfg,
		limiter:    newRateLimiter(cfg.SendRatePerMinute, time.Now),
		reputation: newReputationCollector(cfg.SendingIdentity, cfg.NodeID),
		now:        time.Now,
		readyCh:    make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
}

// Start launches the drain loop and, when the application installed one, the
// digest sweep. Idempotent.
//
// The two are independent. The drain is off when campaigns are disabled
// (MEMQL_CAMPAIGNS_ENABLED=false) or the engine is not wired; the sweep is not,
// because recipients are written on a node whether or not it sends campaigns --
// a signup, an email rule, the portal -- and a recipient written without a digest
// (during a rollout) is found by the slower path until the sweep has filled it in.
// Where the loop runs, a pass drains only while this node holds the cluster's
// drain lease (drain_lease.go); the sweep takes no lease.
func (w *Worker) Start(_ context.Context) {
	w.startOnce.Do(func() {
		defer close(w.readyCh)
		runCtx, cancel := context.WithCancel(context.Background())
		var sweepDone chan struct{}
		if w.digestSweep != nil {
			sweepDone = make(chan struct{})
		}
		drain := w.drainWanted()
		if !drain {
			close(w.doneCh)
		}
		if !drain && sweepDone == nil {
			cancel()
			return
		}
		w.mu.Lock()
		w.cancel = cancel
		w.sweepDoneCh = sweepDone
		w.mu.Unlock()
		w.running.Store(true)
		if drain {
			go w.loop(runCtx)
		}
		if sweepDone != nil {
			go w.digestSweepLoop(runCtx, sweepDone)
		}
	})
}

// drainWanted says whether the drain loop should run on this node, and says why
// when it should not. The decision is DrainRunsHere's, the one the application
// also asks before this node competes for the drain lease (drain_lease.go), so
// the loop and the lease cannot disagree about a node.
func (w *Worker) drainWanted() bool {
	if !w.DrainRunsHere() {
		if !w.cfg.Enabled {
			w.logger.Info("campaigns worker: disabled (MEMQL_CAMPAIGNS_ENABLED=false)")
		} else {
			w.logger.Warn("campaigns worker: no engine wired; not starting")
		}
		return false
	}
	// A loud, ONE-TIME warning rather than a refusal to start. The
	// worker still has work to do without an unsubscribe secret --
	// draining a paused or cancelled job to its terminal status -- and
	// the actual refusal lives at campaignStartSend, where it can be
	// reported to the operator who pressed the button instead of
	// buried in a boot log.
	if reason := w.cfg.RequireUnsubscribe(); reason != "" {
		w.logger.Warn("campaigns worker: one-click unsubscribe is NOT configured, so no campaign can be started", "reason", reason)
	}
	// Said once, loudly: a malformed ladder leaves the ramp OFF, and an
	// operator who configured warming and got none should learn it here
	// rather than by watching a rate that never moves.
	if w.cfg.WarmupStepsError != "" {
		w.logger.Warn("campaigns worker: MEMQL_CAMPAIGNS_WARMUP_STEPS is malformed, so the warming ramp is DISABLED",
			"error", w.cfg.WarmupStepsError)
	} else if w.cfg.WarmupEnabled {
		w.logger.Info("campaigns worker: warming ramp enabled",
			"identity", w.cfg.SendingIdentity, "steps", w.cfg.WarmupSteps)
	}
	return true
}

// Stop cancels the loop.
func (w *Worker) Stop(_ context.Context) {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		cancel := w.cancel
		w.cancel = nil
		sweepDone := w.sweepDoneCh
		w.mu.Unlock()
		if cancel != nil {
			cancel()
			<-w.doneCh
			if sweepDone != nil {
				<-sweepDone
			}
		}
		w.running.Store(false)
	})
}

// SetCompositionGoals installs what starting, cancelling and retrying an email
// composition take from outside this package: the goal starter, the goal
// canceller and the app check. Any of them nil leaves its part refusing on this
// node by name.
func (w *Worker) SetCompositionGoals(starter GoalStarter, canceller GoalCanceller, apps AppReachability) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.goalStarter, w.goalCanceller, w.appReach = starter, canceller, apps
}

func (w *Worker) compositionGoals() (GoalStarter, GoalCanceller, AppReachability) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.goalStarter, w.goalCanceller, w.appReach
}

// Dependency surface.
func (w *Worker) IsRunning() bool                     { return w.running.Load() }
func (w *Worker) Order() int                          { return 12 }
func (w *Worker) ComponentName() common.ComponentName { return WorkerComponent }
func (w *Worker) Ready() <-chan struct{}              { return w.readyCh }

func (w *Worker) loop(ctx context.Context) {
	defer close(w.doneCh)
	w.logger.Info("campaigns worker: started",
		"pollInterval", w.cfg.Poll.String(),
		"batchSize", w.cfg.BatchSize,
		"sendRatePerMinute", w.cfg.SendRatePerMinute,
		"maxAudience", w.cfg.MaxAudience)
	startup := time.NewTimer(w.cfg.StartupDelay)
	defer startup.Stop()
	select {
	case <-ctx.Done():
		return
	case <-startup.C:
	}
	ticker := time.NewTicker(w.cfg.Poll)
	defer ticker.Stop()
	// Boot-time, once, and HERE rather than in Start: the check has to
	// ask the graph a question, and at Start the engine is still coming
	// up. This is the first moment a read can succeed.
	w.WarnOnUnrotatableUnsubscribeSecret(ctx)
	w.DrainOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("campaigns worker: stopped")
			return
		case <-ticker.C:
			w.DrainOnce(ctx)
		}
	}
}

// WarnOnUnrotatableUnsubscribeSecret says, once at boot, when this
// deployment has mailed people while holding exactly ONE unsubscribe
// signing secret (memql#3458).
//
// That state is not broken today and nothing else reports it, which is
// the problem: the operator finds out by rotating the secret, at which
// point every unsubscribe link in every mailbox this cluster has ever
// mailed stops working -- retroactively, silently on our side, and with
// the recipient's spam button as the next event. The condition is
// deliberately narrow so the line means something when it appears:
//
//	previous secret set        nothing to warn about -- a rotation survives
//	nothing ever sent          no links exist yet; setting _PREVIOUS now costs nothing
//	one secret AND sent mail   one careless rotation from breaking every link
//
// Exported so a test drives it directly rather than racing the loop's
// startup timer. A read failure is a debug line, not a warning: at this
// point in boot the likeliest cause is an engine that is not ready, and
// crying wolf about a rotation because a query lost a race is worse than
// silence.
func (w *Worker) WarnOnUnrotatableUnsubscribeSecret(ctx context.Context) {
	if w.cfg.CanRotateUnsubscribeSecret() {
		return
	}
	if w.store == nil || w.store.engine == nil {
		return
	}
	sent, err := w.store.AnyCampaignEverSent(w.systemActorContext(ctx))
	if err != nil {
		w.logger.Debug("campaigns: could not check whether any campaign has sent (engine likely not ready)", "error", err)
		return
	}
	if !sent {
		return
	}
	w.logger.Warn("campaigns: this cluster has already sent campaign mail and holds only ONE unsubscribe signing key. "+
		"MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET_PREVIOUS is unset, so changing MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET would "+
		"invalidate every unsubscribe link already sitting in a recipient's mailbox -- a compliance failure, not a "+
		"degraded feature. Rotate by setting _PREVIOUS to the current value FIRST. "+
		"See docs/public/operate/campaign-sending.md",
		"currentKeyId", UnsubscribeKeyID(w.cfg.UnsubscribeSecret))
}

// DrainOnce runs one pass of the loop. On the node holding the campaign drain
// lease (drain_lease.go) that is the drain: every drainable job, journey,
// welcome and due schedule. On any other node it keeps only this process's
// own send state and asks the database nothing else. Exported so a test
// drives the loop synchronously (the outbound worker's precedent) rather
// than racing a ticker.
func (w *Worker) DrainOnce(ctx context.Context) {
	if !w.holdsDrainLease() {
		w.keepLocalSendState(ctx)
		return
	}
	if err := w.drainWorkflow(ctx); err != nil {
		w.logger.Warn("campaign workflow failed", "error", err)
	}
}

func (w *Worker) processJob(ctx context.Context, systemCtx context.Context, job SendJob) {
	now := w.now().UTC()

	// THE PROVIDER'S limit, half one. A job the provider told us to back
	// off from is left entirely alone until its deadline -- no claim, no
	// read, no send. Claiming first and then discovering the throttle
	// would hold the lease for nothing and block the replica that will be
	// free sooner.
	if !job.ThrottledUntil.IsZero() && now.Before(job.ThrottledUntil) {
		return
	}
	if job.CampaignOwnerUserID == "" {
		w.failJob(systemCtx, job, "send job carries no campaign owner, so there is no identity to run the send under")
		return
	}

	// Cross-replica claim BEFORE any side effect, keyed per (job, progress,
	// roster position). Progress advances whenever a batch produced a
	// terminal outcome, so the next batch claims a fresh key; a batch that
	// produced none re-claims the same key and is correctly blocked until
	// the lease expires, which is what stops a permanently-failing job from
	// spinning on every tick of every replica.
	//
	// The roster position joined the key in memql#3460. Without it, a tick
	// that only SCANNED -- walking past recipients already dealt with,
	// advancing the cursor, producing no terminal outcome -- would re-claim
	// the same key next tick and be blocked for the whole lease. On a large
	// audience that is the difference between advancing every 15 seconds and
	// advancing every 5 minutes.
	if w.claimer != nil {
		key := fmt.Sprintf("%s:%d:%s", job.ID, job.Progress(), cursorFingerprint(job.RosterCursor))
		if !w.claimer.ClaimWithTTL(ctx, sendClaimName, key, w.cfg.ClaimTTL) {
			return
		}
	}

	// Re-read under the claim: an operator may have paused the campaign
	// between the scan and here.
	fresh, ok, err := w.store.JobByID(systemCtx, job.ID)
	if err != nil {
		w.logger.Warn("campaigns worker: could not re-read send job", "job", job.ID, "error", err)
		return
	}
	if !ok || !isDrainable(fresh.Status) {
		return
	}
	job = fresh

	// Marked for the account the job records: the campaign's own work, whoever
	// it names (ownerActorContext).
	ownerCtx := w.ownerActorContext(ctx, job.CampaignOwnerUserID, job.CampaignAccountID)
	campaign, found, err := w.store.CampaignByID(ownerCtx, job.CampaignID)
	if err != nil {
		w.logger.Warn("campaigns worker: could not read campaign", "job", job.ID, "error", err)
		return
	}
	if !found {
		// Either the campaign is gone or campaignOwnerUserId does not own
		// it. Both are terminal for the job and neither is recoverable by
		// retrying, so it fails loudly rather than spinning.
		w.failJob(systemCtx, job, "campaign is not readable as its recorded owner; refusing to send")
		return
	}
	if next, stop := terminalFromCampaignStatus(campaign.Status); stop {
		w.stopJob(systemCtx, job, next, fmt.Sprintf("campaign status is %q", campaign.Status))
		return
	}

	tmpl, found, err := w.store.TemplateByID(ownerCtx, job.TemplateID)
	if err != nil {
		w.logger.Warn("campaigns worker: could not read template", "job", job.ID, "error", err)
		return
	}
	if !found {
		w.failJob(systemCtx, job, "template is not readable; refusing to send")
		return
	}

	if job.TemplateSnapshot != nil {
		if job.TemplateSnapshot.ID != job.TemplateID || job.TemplateSnapshot.Status != "ready" || job.TemplateSnapshot.Subject == "" || job.TemplateSnapshot.TextBody == "" {
			w.failJob(systemCtx, job, "queued template snapshot is invalid; refusing to send")
			return
		}
		tmpl = *job.TemplateSnapshot
	}
	if err := w.validateCampaignOrganization(ownerCtx, campaign, tmpl); err != nil {
		w.failJob(systemCtx, job, err.Error())
		return
	}
	if !sameOrganization(job.CampaignAccountID, campaign.AccountID) || bare(job.AudienceID) != bare(campaign.AudienceID) || bare(job.TemplateID) != bare(campaign.TemplateID) {
		w.failJob(systemCtx, job, "campaign organization or resources changed after this send was queued")
		return
	}

	// The roster is WALKED, one page at a time, with the delivery ledger
	// read for each page rather than for the campaign (memql#3460). Neither
	// read is bounded by the audience's size any more, which is what removed
	// the 5000-recipient wall.
	walk, err := w.walkRoster(ownerCtx, job, now)
	if err != nil {
		w.logger.Warn("campaigns worker: could not walk the audience roster", "job", job.ID, "error", err)
		return
	}

	if len(walk.batch) == 0 {
		if walk.exhausted && !walk.outstanding {
			// A full pass over the audience found nothing outstanding. That
			// is the completion proof, and it is the only one available
			// without holding the whole roster in memory.
			w.completeJob(systemCtx, ownerCtx, job, campaign)
			return
		}
		// Either the pass has more ground to cover, or everything left is
		// waiting out a backoff. Persist the position and leave the job
		// running.
		w.stampWalk(systemCtx, job, walk)
		return
	}

	if err := w.sendBatch(ctx, systemCtx, ownerCtx, &job, campaign, tmpl, walk.batch); err != nil {
		w.logger.Warn("campaigns worker: batch ended early", "job", job.ID, "error", err)
	}
	w.stampWalk(systemCtx, job, walk)
	w.stampProgress(systemCtx, ownerCtx, job)
}

// stampWalk persists where the roster walk got to, so the next tick resumes
// rather than re-scanning from the start of the audience. Best-effort by
// design: a failed stamp costs a re-scan, never a wrong send.
func (w *Worker) stampWalk(systemCtx context.Context, job SendJob, walk rosterWalk) {
	cursor, outstanding := walk.cursor, walk.outstanding
	if err := w.store.UpdateJob(systemCtx, job.ID, SendJobPatch{
		RosterCursor: &cursor, RosterOutstanding: &outstanding,
	}); err != nil {
		w.logger.Warn("campaigns worker: could not record the roster walk position; the next pass re-scans",
			"job", job.ID, "error", err)
	}
}

// sendBatch mails one batch, updating the job's in-memory counters as it
// goes so the caller can stamp them once at the end rather than once per
// recipient.
func (w *Worker) sendBatch(
	ctx context.Context,
	systemCtx, ownerCtx context.Context,
	job *SendJob,
	campaign Campaign,
	tmpl Template,
	batch []batchItem,
) error {
	sender := w.resolveSender()
	if sender == nil {
		w.failJob(systemCtx, *job, "no email sender is registered on this node; refusing to send")
		return errors.New("no email sender registered")
	}
	if reason := w.cfg.RequireUnsubscribe(); reason != "" {
		w.failJob(systemCtx, *job, reason)
		return errors.New(reason)
	}

	// THE IMMEDIATE-START WINDOW (memql#4821). campaignStartSend resolved the
	// identity when the operator pressed the button and then enqueued a job;
	// nothing between that moment and this one re-reads it, and the scheduled
	// path's fire-time check does not run on a job that was never scheduled.
	// So this is the only place covering "the identity was disabled while the
	// job sat in the queue" for a send started by hand.
	//
	// The refusal obeys the environment-versus-authoring split identity.go
	// states: an authoring problem fails the job, because retrying cannot fix
	// it and a job that spins forever tells the operator nothing; an
	// environment problem leaves the job alone with the reason stamped on the
	// campaign row, so a slow engine on one tick does not destroy a send.
	identity, refusal := w.resolveSendIdentity(ownerCtx, campaign)
	if refusal.refused() {
		if refusal.Terminal {
			// failJob also marks the campaign `failed` with this reason, which is
			// where the operator who picked the mailbox looks.
			w.failJob(systemCtx, *job, refusal.Reason)
			return errors.New(refusal.Reason)
		}
		w.stampCampaignError(ownerCtx, campaign.ID, refusal.Reason)
		w.logger.Warn("campaigns worker: cannot resolve the campaign's sending identity yet; will retry",
			"job", job.ID, "campaign", campaign.ID, "reason", refusal.Reason)
		return errors.New(refusal.Reason)
	}

	if job.StartedAt.IsZero() {
		started := w.nowUTC()
		running := "running"
		patch := SendJobPatch{Status: &running, StartedAt: &started}
		// recipientCount is FROZEN at send time, which is what the concept
		// has always said it was -- it was being recomputed from the length
		// of a bounded read on every batch, which is the same measurement
		// mistake that made 5000 a ceiling. A server-side count answers it
		// once, exactly, for an audience of any size (memql#3460).
		if size, err := w.store.RosterSize(ownerCtx, job.AudienceID); err == nil && size > 0 {
			patch.RecipientCount = &size
			job.RecipientCount = size
		} else if err != nil {
			w.logger.Warn("campaigns worker: could not count the audience", "job", job.ID, "error", err)
		}
		_ = w.store.UpdateJob(systemCtx, job.ID, patch)
		job.StartedAt = started
	}

	for _, item := range batch {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		// OUR limit. Non-blocking: an exhausted bucket ends the batch and
		// releases the claim rather than sleeping under it.
		if !w.limiter.Allow() {
			return nil
		}
		stop, err := w.processRecipient(ctx, systemCtx, ownerCtx, job, campaign, tmpl, identity, item)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	return nil
}

// processRecipient handles exactly one address. Returns stop=true when
// the whole batch must end (a provider throttle).
func (w *Worker) processRecipient(
	ctx context.Context,
	systemCtx, ownerCtx context.Context,
	job *SendJob,
	campaign Campaign,
	tmpl Template,
	identity resolvedIdentity,
	item batchItem,
) (bool, error) {
	if err := w.requireSendAuthority(ownerCtx, campaign.AccountID); err != nil {
		return true, err
	}
	r := item.recipient
	if !sameOrganization(campaign.AccountID, r.AccountID) {
		return true, errors.New("campaign recipient belongs to another organization; refusing to send")
	}
	now := w.now().UTC()

	digest := EmailDigest(r.Email)
	if digest == "" {
		// Not a suppression and not a transport failure: the address
		// cannot be mailed at all, and retrying it will never help.
		// Terminal `failed` with the reason on the row.
		w.recordFailed(ownerCtx, job, campaign, r, item.attempts+1, "recipient address is not a usable email address")
		return false, nil
	}

	// SUPPRESSION FIRST -- before the recipient row's own state. This
	// ordering IS the "outranks every audience" rule: an address
	// re-imported after a bounce has a recipient row saying `subscribed`,
	// and the cluster list is what still refuses it.
	if sup, found, err := w.store.SuppressionForSend(systemCtx, campaign.AccountID, digest); err == nil && found {
		w.recordSkipped(ownerCtx, job, campaign, r, sup.Reason)
		// Converge this operator's own row onto the cluster verdict, so
		// the audience view stops showing the address as sendable. Done
		// under the OWNER's actor: the cluster list is authoritative, but
		// only the owner may write the owner's row.
		if status := recipientStatusFor(sup.Reason); status != "" && r.SubscriptionStatus != status {
			at := sup.SuppressedAt
			if at.IsZero() {
				at = now
			}
			if err := w.store.SetRecipientSubscription(ownerCtx, r.ID, status, at); err != nil {
				w.logger.Warn("campaigns worker: could not converge recipient subscription", "error", err)
			}
		}
		return false, nil
	} else if err != nil {
		// A suppression lookup that FAILED must not be read as "not
		// suppressed". Skip the recipient this batch and try again next
		// tick: a delayed message is recoverable, a message sent to
		// somebody who opted out is not.
		w.logger.Warn("campaigns worker: suppression lookup failed; leaving recipient for the next batch",
			"job", job.ID, "error", err)
		return true, nil
	}

	if r.SubscriptionStatus != "" && r.SubscriptionStatus != "subscribed" {
		w.recordSkipped(ownerCtx, job, campaign, r, r.SubscriptionStatus)
		return false, nil
	}

	// The template is the frozen copy the job was queued with when it has one,
	// so the view link names what was reviewed and sent and not what the
	// template has become since. The sender it names is the one the footer shows
	// (footerSender), which is the options' business and so comes first.
	opts := w.renderOptions(ownerCtx, campaign, identity, r.ID)
	links, err := w.messageLinks(linkRequest{
		OwnerUserID: job.CampaignOwnerUserID, RecipientID: r.ID, CampaignID: campaign.ID, AccountID: campaign.AccountID,
		EmailDigest: digest, TemplateID: tmpl.ID, TemplateRevision: tmpl.Revision,
		CampaignName: campaign.Name, SenderName: footerSender(opts),
	})
	if err != nil {
		w.failJob(systemCtx, *job, "cannot mint the links for the message: "+err.Error())
		return true, err
	}
	opts.Links = links
	msg, err := renderMessage(campaign, tmpl, r, opts)
	if err != nil {
		// Mirrors the mint failure above: a message we cannot render is a job
		// that cannot proceed, not a recipient to skip silently.
		reason := "cannot render the message: " + err.Error()
		var fault templateFault
		if errors.As(err, &fault) {
			// The template's author reads this on the campaign. It is already a
			// sentence that says what to fix; a wrapper would only bury it.
			reason = fault.Error()
		}
		w.failJob(systemCtx, *job, reason)
		return true, err
	}

	msg.IntentID = "campaign:" + bare(campaign.ID) + ":recipient:" + bare(r.ID)
	msg.DeliveryID = deliveryRowID(campaign.ID, r.ID)
	reserved, release, reserveErr := w.reserveDelivery(ctx, msg, identity.SendAs, providerLedgerLock(campaign.ID))
	if reserveErr != nil {
		err = reserveErr
	} else {
		defer release() // Provider feedback waits until the delivery ledger is written.
		ownerCtx = email.CopyDeliveryGates(ownerCtx, reserved)
		sendCtx, cancel := context.WithTimeout(reserved, w.cfg.SendTimeout)
		err = w.deliver(sendCtx, msg, identity.SendAs)
		cancel()
	}
	// A lock that was busy is nothing attempted: the message was never judged and
	// no attempt is spent on it. It is handled as the pause a provider asks for --
	// the delivery stays retryable and the job waits a moment, so the rest of the
	// batch does not spend the same busy lock one recipient at a time.
	if err != nil && memql.IsWriteGateBusy(err) {
		if _, throttled := email.IsThrottled(err); !throttled {
			err = &email.SendError{Throttled: true, RetryAfter: gateBusyRetry, Detail: err.Error(), Cause: err}
		}
	}

	attempts := item.attempts + 1
	if err == nil {
		job.SentCount++
		w.sentTotal.Add(1)
		// `accepted`, not `delivered`: the transport took it, and whether it
		// lands is what the feedback path reports later (memql#3462). Keyed on
		// the RESOLVED identity since memql#4821, which is what finally gives
		// reputationWindow.sendingIdentity more than one possible value.
		w.reputation.observeAs(now, identity.Label, r.Email, "accepted")
		w.noteActiveIdentity(identity.Label)
		if derr := w.recordWorkerDelivery(ownerCtx, Delivery{
			CampaignID: campaign.ID, RecipientID: r.ID, Email: r.Email,
			Status: "sent", SentAt: now, Attempts: attempts,
			AccountID: campaign.AccountID,
		}); derr != nil {
			// The message IS sent. A ledger write that fails leaves the
			// recipient eligible again next batch, which risks ONE
			// duplicate -- and that is the right side to fail on, because
			// the alternative (assume it landed) risks silently never
			// mailing somebody. Logged loudly so it is not invisible.
			w.logger.Error("campaigns worker: delivered but could not record the delivery; recipient may be re-mailed once",
				"job", job.ID, "error", derr)
		}
		return false, nil
	}

	// THE PROVIDER'S limit, half two. A throttle is not this recipient's
	// failure: the message was never accepted or rejected on its merits,
	// so the delivery row stays retryable and the whole JOB parks until
	// the provider's own deadline.
	if wait, throttled := email.IsThrottled(err); throttled {
		if wait <= 0 {
			wait = w.cfg.DefaultThrottle
		}
		until := now.Add(wait)
		if uerr := w.store.UpdateJob(systemCtx, job.ID, SendJobPatch{ThrottledUntil: &until}); uerr != nil {
			w.logger.Warn("campaigns worker: could not record the throttle deadline", "error", uerr)
		}
		job.ThrottledUntil = until
		_ = w.recordWorkerDelivery(ownerCtx, Delivery{
			CampaignID: campaign.ID, RecipientID: r.ID, Email: r.Email,
			Status: "pending", Attempts: item.attempts, LastError: err.Error(),
			NextAttemptAt: until, AccountID: campaign.AccountID,
		})
		w.logger.Warn("campaigns worker: provider throttled the send; parking the job",
			"job", job.ID, "until", until.Format(time.RFC3339), "error", err)
		return true, nil
	}

	if email.IsPermanent(err) || attempts >= w.cfg.MaxAttempts {
		w.recordFailed(ownerCtx, job, campaign, r, attempts, err.Error())
		return false, nil
	}

	next := now.Add(backoffFor(attempts))
	if derr := w.recordWorkerDelivery(ownerCtx, Delivery{
		CampaignID: campaign.ID, RecipientID: r.ID, Email: r.Email,
		Status: "pending", Attempts: attempts, LastError: err.Error(), NextAttemptAt: next,
		AccountID: campaign.AccountID,
	}); derr != nil {
		w.logger.Warn("campaigns worker: could not record a retryable delivery", "error", derr)
	}
	return false, nil
}

// reserveDelivery asks the transport for whatever it must hold before it can begin
// delivering msg (email.Reserver), and returns the context to deliver with and the
// function that gives it back. A transport with nothing to reserve, and a test's
// send hook, reserve nothing.
func (w *Worker) reserveDelivery(ctx context.Context, msg email.Message, as email.SendAs, gateKeys ...string) (context.Context, func(), error) {
	if w.sendHook != nil {
		return ctx, func() {}, nil
	}
	if reserver, ok := w.resolveSender().(email.Reserver); ok {
		return reserver.Reserve(ctx, msg, as, gateKeys...)
	}
	return ctx, func() {}, nil
}

// deliver hands one message to the transport as the resolved identity.
//
// `as` is a PARAMETER rather than a header on the message, and that placement
// is the SPF/DKIM argument made structural (design D5): Message stays
// From-less and the renderer still refuses a caller-supplied From, so the
// only thing that can name a sending mailbox is a senderIdentity row the
// operator declared. A zero-valued SendAs means the configured default, which
// is what every campaign sent before identities existed.
func (w *Worker) deliver(ctx context.Context, msg email.Message, as email.SendAs) error {
	sender := w.resolveSender()
	if sender == nil {
		return errors.New("campaigns: no email sender registered")
	}
	if w.sendHook != nil {
		return w.sendHook(ctx, sender, msg, as)
	}
	return sender.Send(ctx, msg, as)
}

// renderOptions assembles everything one rendered message needs beyond the
// campaign / template / recipient triple, except its links: they carry the name
// the footer shows, which these options decide, so the caller makes them after
// and sets them.
//
// It runs under the OWNER's context because the one read it makes -- the
// account's display name for {{accountName}} -- is composite-tier and belongs
// to the campaign's owner. A failure there is deliberately not an error: an
// account that does not resolve renders the tag empty, which is the tag's
// documented behaviour for an untied campaign, and an archived client must
// not be able to stop a send.
func (w *Worker) renderOptions(ownerCtx context.Context, campaign Campaign, identity resolvedIdentity, recipientID string) RenderOptions {
	accountName, err := w.emailOrganizationName(ownerCtx, campaign.AccountID)
	if err != nil {
		w.logger.Debug("campaigns worker: could not resolve the campaign's account name for {{accountName}}",
			"campaign", campaign.ID, "error", err)
	}
	return RenderOptions{
		ReplyTo:     replyToFor(campaign, identity),
		AccountName: accountName,
		// The footer names the display name the message goes out under.
		SenderName: identity.SendAs.FromName,
		Tracking:   w.cfg.trackingRenderFor(campaign, deliveryRowID(campaign.ID, recipientID)),
	}
}

// allowSend takes one token from the send-rate bucket.
//
// Nil-tolerant for the same reason nowUTC is: a Worker built by struct
// literal to drive one handler has no limiter, and a nil dereference there
// would be a panic in a code path that has nothing to do with pacing. A
// worker with no limiter has no configured rate to respect, so it allows --
// the alternative, refusing every send, would make an unwired field fail
// closed in a way no caller could diagnose.
func (w *Worker) allowSend() bool {
	if w.limiter == nil {
		return true
	}
	return w.limiter.Allow()
}

// nowUTC is the worker's clock, tolerating a zero-valued Worker. Tests
// construct one by struct literal to drive a single handler, and a nil `now`
// there would be a panic in a code path that has nothing to do with time.
func (w *Worker) nowUTC() time.Time {
	if w.now == nil {
		return time.Now().UTC()
	}
	return w.now().UTC()
}

func (w *Worker) resolveSender() email.Sender {
	if w.resolve == nil {
		return nil
	}
	return w.resolve()
}

// recordSkipped and recordFailed take the CAMPAIGN rather than its id
// (epic memql#5165, section J): the delivery row carries the client tie, and
// every caller already holds the row it comes from. Passing the id and reading
// the account back would be a query per skipped recipient on the send path.
func (w *Worker) recordSkipped(ownerCtx context.Context, job *SendJob, campaign Campaign, r Recipient, reason string) {
	job.SkippedCount++
	w.skipTotal.Add(1)
	if err := w.recordWorkerDelivery(ownerCtx, Delivery{
		CampaignID: campaign.ID, RecipientID: r.ID, Email: r.Email,
		Status: "skipped", SkipReason: reason, AccountID: campaign.AccountID,
	}); err != nil {
		w.logger.Warn("campaigns worker: could not record a skipped delivery", "error", err)
	}
}

func (w *Worker) recordFailed(ownerCtx context.Context, job *SendJob, campaign Campaign, r Recipient, attempts int, detail string) {
	job.FailedCount++
	w.failedTotal.Add(1)
	if err := w.recordWorkerDelivery(ownerCtx, Delivery{
		CampaignID: campaign.ID, RecipientID: r.ID, Email: r.Email,
		Status: "failed", Attempts: attempts, LastError: detail, AccountID: campaign.AccountID,
	}); err != nil {
		w.logger.Warn("campaigns worker: could not record a failed delivery", "error", err)
	}
}

// noteActiveIdentity records that this process has mailed as one identity, so
// the warming ramp knows there is a ladder to evaluate for it.
//
// Process-local and deliberately not persisted. The ramp's own state rows are
// the durable record; this set only decides which of them THIS replica
// re-evaluates on its next pass, and a replica that has sent nothing has
// nothing to re-evaluate beyond the configured default.
func (w *Worker) noteActiveIdentity(label string) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeIdentities == nil {
		w.activeIdentities = map[string]bool{}
	}
	w.activeIdentities[label] = true
}

// stampCampaignError puts a send-level refusal where the operator reads it.
//
// The same reasoning refuseScheduledSend records: a reason that lives only in
// a node log recreates the silence these features exist to remove. It writes
// lastError and NOTHING else -- in particular not a status -- so an
// environment refusal leaves the campaign exactly as it was, still sending,
// with an explanation attached.
func (w *Worker) stampCampaignError(ownerCtx context.Context, campaignID, reason string) {
	detail := truncateError(reason)
	if err := w.store.UpdateCampaignProgress(ownerCtx, campaignID, CampaignProgress{LastError: &detail}); err != nil {
		w.logger.Warn("campaigns worker: could not record a send-level refusal on the campaign",
			"campaign", campaignID, "error", err)
	}
}

func (w *Worker) stampProgress(systemCtx, ownerCtx context.Context, job SendJob) {
	hold, current, freshCampaign, err := w.progressWrite(systemCtx, ownerCtx, job)
	if err != nil {
		w.logger.Warn("campaigns: progress coordination failed", "job", job.ID, "error", err)
		return
	}
	if hold == nil {
		return
	}
	defer hold.Release()
	jobVersion := memql.VersionTimeAfter(current.CreatedAt, w.nowUTC())
	campaignVersion := memql.VersionTimeAfter(freshCampaign.CreatedAt, w.nowUTC())
	sent, skipped, failed := job.SentCount, job.SkippedCount, job.FailedCount
	jobPatch := SendJobPatch{VersionTime: &jobVersion, SentCount: &sent, SkippedCount: &skipped, FailedCount: &failed}
	// The SAME three counters on both rows since memql#4823. They were
	// deliberately identical apart from `skipped`, which was on the job and
	// not the campaign -- so the number an operator most needs was the one
	// number their browser could not read.
	campaignPatch := CampaignProgress{VersionTime: &campaignVersion, SentCount: &sent, SkippedCount: &skipped, FailedCount: &failed}
	// Only carried when it is known. The count is taken once, at send time,
	// and a zero here would blank a figure the operator is watching rather
	// than leave it alone.
	if job.RecipientCount > 0 {
		count := job.RecipientCount
		jobPatch.RecipientCount = &count
		campaignPatch.RecipientCount = &count
	}
	if err := commitCampaignProgress(systemCtx, hold, func(commit context.Context) error { return w.store.UpdateJob(commit, job.ID, jobPatch) }); err != nil {
		w.logger.Warn("campaigns worker: could not stamp job progress", "error", err)
	}
	if err := commitCampaignProgress(ownerCtx, hold, func(commit context.Context) error {
		return w.store.UpdateCampaignProgress(commit, job.CampaignID, campaignPatch)
	}); err != nil {
		w.logger.Warn("campaigns worker: could not stamp campaign progress", "error", err)
	}
}

func (w *Worker) completeJob(systemCtx, ownerCtx context.Context, job SendJob, campaign Campaign) {
	hold, current, freshCampaign, err := w.progressWrite(systemCtx, ownerCtx, job)
	if err != nil {
		w.logger.Warn("campaigns: progress coordination failed", "job", job.ID, "error", err)
		return
	}
	if hold == nil {
		return
	}
	defer hold.Release()
	jobVersion := memql.VersionTimeAfter(current.CreatedAt, w.nowUTC())
	campaignVersion := memql.VersionTimeAfter(freshCampaign.CreatedAt, w.nowUTC())
	now := w.nowUTC()
	done := "completed"
	cleared := ""
	sent, skipped, failed := job.SentCount, job.SkippedCount, job.FailedCount
	jobPatch := SendJobPatch{VersionTime: &jobVersion,
		Status: &done, CompletedAt: &now,
		SentCount: &sent, SkippedCount: &skipped, FailedCount: &failed,
		RosterCursor: &cleared,
	}
	sentStatus := "sent"
	campaignPatch := CampaignProgress{VersionTime: &campaignVersion,
		Status: &sentStatus, CompletedAt: &now,
		SentCount: &sent, SkippedCount: &skipped, FailedCount: &failed,
	}
	if job.RecipientCount > 0 {
		count := job.RecipientCount
		jobPatch.RecipientCount = &count
		campaignPatch.RecipientCount = &count
	}
	if err := commitCampaignProgress(systemCtx, hold, func(commit context.Context) error { return w.store.UpdateJob(commit, job.ID, jobPatch) }); err != nil {
		w.logger.Warn("campaigns worker: could not complete send job", "error", err)
	}
	if err := commitCampaignProgress(ownerCtx, hold, func(commit context.Context) error {
		return w.store.UpdateCampaignProgress(commit, job.CampaignID, campaignPatch)
	}); err != nil {
		w.logger.Warn("campaigns worker: could not complete campaign", "error", err)
	}
	w.logger.Info("campaigns worker: campaign complete",
		"campaign", campaign.ID, "recipients", job.RecipientCount,
		"sent", job.SentCount, "skipped", job.SkippedCount, "failed", job.FailedCount)
}

// failJob ends a send job terminally and carries the failure to its campaign.
//
// The job row is clusterOwner-tier and the operator never reads it; the
// campaign is the row they do read. Failing only the job left the campaign
// reading `sending` behind a job nothing would ever drain again -- a send that
// looks in flight and is not (memql#6022) -- so the failure and its reason are
// written to both.
//
// The campaign write is the OWNED-tier one, made under the campaign owner's
// borrowed identity, marked for the job's account, exactly like completeJob's.
// A job that names no owner fails without it: ownerActorContext hands a blank
// owner back the engine's own context, and the campaign must not be written as
// the cluster.
//
// Both writes are best-effort and independent -- a failed one is logged, never
// returned, and the job's failure does not wait on the campaign's.
func (w *Worker) failJob(systemCtx context.Context, job SendJob, reason string) {
	now := w.now().UTC()
	status := "failed"
	detail := truncateError(reason)
	if err := w.store.UpdateJob(systemCtx, job.ID, SendJobPatch{
		Status: &status, LastError: &detail, CompletedAt: &now,
	}); err != nil {
		w.logger.Warn("campaigns worker: could not fail send job", "error", err)
	}
	if job.CampaignOwnerUserID != "" {
		ownerCtx := w.ownerActorContext(systemCtx, job.CampaignOwnerUserID, job.CampaignAccountID)
		if err := w.store.UpdateCampaignProgress(ownerCtx, job.CampaignID, CampaignProgress{
			Status: &status, LastError: &detail, CompletedAt: &now,
		}); err != nil {
			w.logger.Warn("campaigns worker: could not mark the campaign of a failed send job as failed",
				"job", job.ID, "campaign", job.CampaignID, "error", err)
		}
	}
	w.logger.Warn("campaigns worker: send job failed", "job", job.ID, "reason", reason)
}

func (w *Worker) stopJob(systemCtx context.Context, job SendJob, status, reason string) {
	detail := truncateError(reason)
	if err := w.store.UpdateJob(systemCtx, job.ID, SendJobPatch{Status: &status, LastError: &detail}); err != nil {
		w.logger.Warn("campaigns worker: could not stop send job", "error", err)
	}
}

// systemActorContext builds the engine's own operator identity.
//
// Role owner, and that is the deliberate part: the two engine concepts
// declare the clusterOwner tier, and the read gate resolves that tier
// through auth.IsClusterOwner() with no other way in. The alternative
// would be an escape hatch in the enforcement layer, which is strictly
// worse -- a bypass is available to every caller that can reach it,
// whereas an identity is only as powerful as the queries it is used for.
// Every use of this context in this package is a named construct over
// operational campaign state or a verified inbound delivery; nothing here
// reads a recipient under it.
// emailOrganizationName is the name an organization's own email shows for it
// ({{accountName}}), read as the system. A send runs as the owner of its
// campaign or automation, a borrowed bare user, and the account concept hides
// from that user every organization it did not create, so the tag rendered empty
// for exactly the organizations an operator or a deploy created. The account id
// is the campaign's own, so the read answers nothing the email would not show.
func (w *Worker) emailOrganizationName(ctx context.Context, accountID string) (string, error) {
	return w.store.AccountName(w.systemActorContext(ctx), accountID)
}

func (w *Worker) systemActorContext(ctx context.Context) context.Context {
	claims := map[string]any{"sub": systemCampaignsActor, "role": "owner"}
	ctx = auth.ContextWithClaims(ctx, claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, &auth.AccessContext{
		UserId: systemCampaignsActor,
		Role:   auth.RoleOwner,
		// Unranked + Synthetic (epic memql#4832, D4): the drain worker acting
		// as the cluster. RoleOwner is what buys the cluster-owner escape for
		// its clusterOwner-tier reads; it is not a rung, and a rank-strict
		// concept must not read it as an owner writing a PEER owner's row --
		// a send job that silently drains nothing looks exactly like a queue
		// with nothing in it. The OWNED-tier work rides ownerActorContext
		// below, which borrows a real person and is deliberately not
		// Synthetic.
		Unranked:  true,
		Synthetic: true,
	})
}

// ownerActorContext is THE ONE BORROW this package makes, and the only place
// it marks work as unattended (client approval design, step 1; Task B9): the
// row's owner becomes the actor for every owned-tier read and write, and the
// borrow is then marked as work the server does for the account the row
// records (auth.ContextWithUnattendedAccount). In that order, because the mark
// holds only for the person the context carries when it is set.
//
// auth.ContextWithUserActor sets all three surfaces (claims, TokenInfo,
// AccessContext) because `createdBy` and `actor.userId` read different ones
// (memql#2989) -- and a delivery row whose ownerUserId came out empty would be
// a row nobody can read.
//
// WHY THE MARK. Nothing changes who owns a row, so a campaign, a series, a
// journey, a rule's mail and a storefront's welcome keep naming the person who
// built them, who may since have been removed from the client account they
// belong to, or never placed in it. Judged as that person, the client boundary
// refuses the account's rows: the client's own people could not send a
// campaign whose owner is outside ("campaign is not readable as its recorded
// owner; refusing to send"), and no series, journey, welcome, open, click,
// opt-out or provider verdict of that account would land. Marked, the borrow
// reaches the row's own account as well as everything the owner may reach. The
// mark changes no owner and makes the owner no reader: the same person in
// their own session reads none of it.
//
// A BLANK ACCOUNT MARKS NOTHING, which is how a caller says the borrow is a
// person's wish, or that no account is in hand. A BLANK OWNER borrows nothing
// and marks nothing: ctx comes back unchanged, as auth.ContextWithUserActor
// leaves it, so no mark is ever set for whichever actor the caller carried (a
// job that names no owner fails without this borrow, failJob).
//
// Every caller, the row it acts for, and where its account comes from. Each
// account is read off a row in the same call, or carried inside a link this
// server signed, never taken from a request:
//
//   - a campaign's send job: the drain (processJob), a terminal failure
//     (failJob) and a scheduled send coming due (promoteSchedule, schedule.go),
//     each with job.CampaignAccountID, copied off the campaign row when the
//     job was queued. The job names the CAMPAIGN's owner, whoever pressed
//     Send, and the press was judged then in that person's own session; so a
//     send the outside owner queued before the account removed them goes out
//     like one the client's own people queued.
//   - a series' next occurrence (promoteSeries, series.go): the series row's
//     accountId (seriesCampaign).
//   - a journey: the drain's enrollment (runJourney) and step
//     (advanceEnrollment, journey.go), and the retry of a failed run a person
//     asked for (retryEnrollment, journey_retry.go; that person was judged
//     first, by their own read of the automation), each with the journey row's
//     account; a confirmation that nudges a waiting run (nudgeEnrollment,
//     email_link_store.go) with the journey row's account too.
//   - a storefront's welcome (sendNewsletterWelcome, newsletter.go): the signup
//     row's accountId.
//   - the routes reached from an email already sent: an open or a click
//     (TrackingHandler.record, tracking.go) with the account read off the
//     same send-job row as the owner (CampaignOwnerAndAccountForSend); an
//     opt-out (unsubscribe.go, both borrows, and the preferences page's through
//     unsubscribeMailbox) and a recipient's page (email_links.go) with the
//     account signed into the link. A legacy u2 unsubscribe link carries none,
//     so it marks nothing: a known limit, pinned by
//     TestALegacyLinkOfASenderOutsideIsNotMarked.
//   - a provider's verdict: the consent event behind a bounce or a complaint
//     (recordFeedbackConsent, feedback_ingest.go) with the account read off
//     the same send-job row as the owner; the record of a provider bounce
//     (ApplyAzureDelivery, azure_feedback.go) with report.AccountID, which was
//     checked against the delivery's own row, and which then keeps the
//     receiver's operator authority for the same person (azure_feedback.go
//     says why; the mark holds, because the person is unchanged).
//   - a deferred single send (retryDeferredSends, deferred_send.go): the
//     delivery row's accountId when the row names what it came from, a rule
//     (emailRuleId) or a pack's row on the row lane (rowConcept, which only a
//     trusted job can send); "" for a send one person made by hand, which is
//     that person's wish: its retry is judged as them and is not sent once
//     they are outside the account
//     (TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside).
//   - a row message's outcome (rowMessageOutcome, send_row.go): the delivery
//     row's accountId. The receipt it reads is its owner's own row, so the
//     mark changes nothing there; it is marked like every other borrow of the
//     package, and says so.
//
// The package-level twin in unsubscribe.go delegates here, for the handlers
// that hold no Worker.
//
// A NEW CALLER decides whether its borrow is the row's own work or a person's
// wish, says which here, and changes this function's count on the gate's list
// (unattended_callers_test.go at the repository root, which asks the owner's
// decision for every caller). Regression tests: client_boundary_db_test.go.
func (w *Worker) ownerActorContext(ctx context.Context, ownerUserID, account string) context.Context {
	if strings.TrimSpace(ownerUserID) == "" {
		return ctx
	}
	return auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, ownerUserID), account)
}

// --- pure helpers -------------------------------------------------------

type batchItem struct {
	recipient Recipient
	attempts  int
}

func isDrainable(status string) bool { return status == "queued" || status == "running" }

// terminalFromCampaignStatus maps the CAMPAIGN's status onto what the job
// should do. The campaign row is what an operator manipulates, so it is
// authoritative over the job -- pausing a campaign has to stop its send
// even though the operator never touched the job row.
func terminalFromCampaignStatus(status string) (string, bool) {
	switch status {
	case "sending":
		return "", false
	case "paused":
		return "paused", true
	case "cancelled":
		return "cancelled", true
	case "sent":
		return "completed", true
	default:
		// draft / scheduled / failed: the campaign is not in a state that
		// authorizes a send, so the job pauses rather than failing --
		// resuming is one status change away and nothing has been lost.
		return "paused", true
	}
}

// recipientStatusFor maps a suppression reason onto the recipient row's
// own subscription enum. `manual` deliberately maps to `unsubscribed`:
// the recipient enum has no operator-suppression state, and inventing one
// would mean a schema change for a case where "do not mail this person"
// is exactly what unsubscribed already means.
func recipientStatusFor(reason string) string {
	switch reason {
	case "unsubscribed", "manual":
		return "unsubscribed"
	case "hard_bounce":
		return "bounced"
	case "complaint":
		return "complained"
	default:
		return ""
	}
}

// backoffFor returns the delay before the given (1-based) attempt's
// retry: bounded exponential with +-20% jitter.
func backoffFor(attempt int) time.Duration {
	d := backoffBase
	for i := 1; i < attempt; i++ {
		d *= backoffFactor
		if d >= backoffCap {
			d = backoffCap
			break
		}
	}
	jitter := 1 + (rand.Float64()*0.4 - 0.2)
	j := time.Duration(float64(d) * jitter)
	if j > backoffCap {
		j = backoffCap
	}
	return j
}
