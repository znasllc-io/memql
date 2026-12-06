package packages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/znasllc-io/memql/component/edge"
	"github.com/znasllc-io/memql/component/identity/githubapp"
	"github.com/znasllc-io/memql/core/logger"
)

// The D6 stage order. It is written down once, here, and every traversal reads
// it from this slice rather than from a switch of its own -- a second copy is a
// second opinion about the one law the epic turns on.
//
// stage -> roll -> publish, REVERSED on rollback, so the app and the schema
// never disagree in either direction. A failure anywhere before `publishing`
// leaves every site serving exactly what it was serving: nothing the internet
// can see has moved yet. That is what makes a partial deploy structurally
// impossible rather than merely unlikely.
var stageOrder = []string{
	StatusAnalyzing,
	StatusAwaitingConfirm,
	StatusBuilding,
	StatusStagingDsl,
	StatusRolling,
	StatusSeedingEmail,
	StatusPublishing,
}

// Deployment statuses, mirroring the enum on v1:platform:packageDeployment.
const (
	StatusAnalyzing       = "analyzing"
	StatusAwaitingConfirm = "awaiting_confirm"
	StatusBuilding        = "building"
	// STATUS SPELLING, and it is not cosmetic. The stage is "stage" in the D6
	// law and every other status here is a plain gerund, so this wants to be
	// "staging" -- and it cannot be. TestNoEnvironmentBranchingInEngineCode
	// fails the build on engine code naming a deployment tier, matching the
	// COMPLETE literal "staging" case-insensitively, and its exemption map is
	// EMPTY by design: an entry there claims a component's JOB is telling
	// deployments apart, which would be false here.
	//
	// So the value says which of several things is being staged, which it
	// should have said anyway -- and the suffix is exactly what takes it out
	// of the gate's match (the gate's own comment names "deploy_staging" as
	// the shape that does not trip it). Do not "tidy" this back to "staging";
	// the build will refuse it, in a file that has nothing to do with deploys.
	StatusStagingDsl = "staging_dsl"
	StatusRolling    = "rolling"
	// StatusSeedingEmail is email as code (email_seed.go): the package's email/
	// files synced into its organization, after the roll (a template may use
	// the DSL just rolled) and before the publish. A run enters it only when a
	// file changed, and it never fails the deploy, so it moves nothing a
	// visitor is served. Not cancellable: it is past the roll.
	StatusSeedingEmail = "seeding_email"
	StatusPublishing   = "publishing"
	StatusSucceeded    = "succeeded"
	StatusRefused      = "refused"
	StatusFailed       = "failed"
	// StatusAbandoned is the sweep's (epic memql#4900, task memql#4902): a run
	// that stopped saying it was alive. Terminal, and deliberately NOT a flavour
	// of failed -- see sweep.go.
	StatusAbandoned = "abandoned"
	// StatusCancelled is a PERSON's stop (epic memql#4937, D3). Terminal, and
	// deliberately not a flavour of failed -- nothing broke, and a stop is
	// honoured only before the roll (CancellableStage), so nothing was published
	// and every site is still serving what it was serving.
	//
	// The distinction between these two terminal words is WHO DECIDED:
	// abandoned is a silence this cluster OBSERVED, cancelled is a choice
	// somebody MADE. Collapsing them would report a person's own click back to
	// them as a fault.
	StatusCancelled = "cancelled"
)

// Actor is what the pipeline knows about who asked.
//
// MayDeployDsl is carried as a resolved boolean rather than re-derived inside
// each stage: the D9 gate has to answer it at deploy START, before any build
// or stage, and a gate that re-asked later could pass a package whose first
// stages had already run.
//
// It is resolved ONCE, at the actorFromContext seam in result.go, and that is
// forced rather than stylistic -- this file and rollback.go import no
// component/auth, because Deps exists to keep the D6 state machine testable
// with no cluster behind it.
//
// == auth.CanAuthor: owner or developer, and admin deliberately NOT (#1529
// section 4). The zero value is the fail-closed direction, which is what makes
// the no-access-context branch in result.go correct with nothing further to
// write.
type Actor struct {
	UserId       string
	MayDeployDsl bool
}

// StoreResolver answers which v1:shopify:store row a myshopify.com domain
// names on THIS cluster, as a bare row id, or "" when there is no such row the
// caller may read and attach. `bound` is the store the site is bound to now
// ("" for none): answering that same store is leaving the binding alone, which
// takes no store part, so the resolver asks for the part only on a change.
// `account` is the organization the site belongs to, or will on create; the
// part is asked there as well as of the caller (memql#5598).
//
// Declared here rather than beside its siblings, and the difference is the
// reason they are scattered: CredentialResolver lives in credentials.go
// because it returns a type that file owns, and RoleResolver lives in
// autodeploy.go because it returns an auth.Role and pipeline.go imports no
// component/auth. This one takes and returns strings, so it has no such pull
// and belongs beside the field that holds it.
//
// A MISS IS "", NOT AN ERROR. An error means the read itself failed and the
// run stops on it; an empty answer means the question was asked and this
// cluster has no store by that name, which is the refusal a person repairs.
type StoreResolver func(ctx context.Context, domain, bound, account string) (string, error)

// Deps is the pipeline's whole outside world. Every field is an interface so
// the state machine is testable end to end with no cluster, no network and no
// object storage -- which is what the D6 ordering law needs, because "the
// publish never happened" is only assertable if the test can see the publish.
type Deps struct {
	Store   *store
	Fetcher Fetcher
	Assets  AssetImporter
	Builder Builder
	// FleetBuilder builds a deployable whose target needs the person's own
	// machine (task memql#4904). Nil on every node that holds no worker
	// streams, and nil is the ANSWER rather than a gap: a target asking for
	// the fleet on a cluster with no fleet route is refused by name at the
	// build stage, which is where every other missing surface is refused.
	FleetBuilder Builder
	Stager       Stager
	Roller       Roller
	Publisher    SitePublisher
	Auditor      Auditor
	Logger       *slog.Logger
	Limits       Limits
	Now          func() time.Time
	// NewId mints deployment and site ids. Injected so a test reads a stable
	// timeline rather than a random one.
	NewId func(prefix string) string
	// Credentials unseals a package's source credential under its owner's
	// actor (epic memql#4885, D10). Shared by the fetcher and the D11 poll,
	// which is the point of it living here: the two paths that present a
	// bearer to GitHub resolve it through ONE function, so "refused for a
	// credential the owner cannot read" cannot be true on one path and false
	// on the other. Nil on a node that cannot resolve credentials; a package
	// naming one is then refused rather than fetched anonymously.
	Credentials CredentialResolver
	// Roles resolves a user's current cluster role.
	//
	// Injected for the same reason Credentials is, and used by the same path:
	// the auto-deploy feed runs on a schedule with nobody attached, so there
	// is no request actor to take an authority from. It cannot take one from
	// the context either -- the feed borrows the owner's IDENTITY through
	// auth.ContextWithUserActor, which deliberately stamps a RANKLESS WRITER,
	// so resolving the D9 answer from that context can only ever say no
	// (see TestBorrowedAuthorityDoesNotCarryTheD9Authority).
	//
	// NIL IS THE ANSWER, NOT A GAP: a DSL-carrying automatic run on a node
	// that cannot resolve roles is refused by the D9 gate rather than
	// deployed under a blank authority. Manual deploys never reach this --
	// they resolve through actorFromContext.
	Roles RoleResolver
	// Stores resolves the v1:shopify:store row a storefront's manifest NAMES,
	// by its myshopify.com domain, to the bare row id (epic memql#5530, issue
	// memql#5540). Returns "" for a miss.
	//
	// It runs under the CALLER's actor, deliberately, which is the same answer
	// updateSiteStoreBinding's Go guard gives: a caller who may not read a
	// store, or may read it but not attach it, may not bind a storefront to
	// it. A store reads at developer and above (Connect Shopify, D3), so
	// resolving under the deployment instead would let anyone who can deploy a
	// package reach the stores the deployment can.
	//
	// NIL IS AN ANSWER, NOT A GAP, as it is for Credentials: a node that
	// cannot resolve stores attaches none, so a first deploy places an
	// unattached draft with a note (Connect Shopify, D5), which the go-live
	// rule keeps away from shoppers until a store is connected.
	Stores StoreResolver

	// PeekCredentials is the PROBE's resolver (epic memql#4885, D11): the
	// same read, the same two refusals, and no lastUsedAt heartbeat -- a
	// probe is a question, not a fetch, and it writes nothing. A separate
	// field rather than a flag on Credentials so a test can see which of the
	// two a path reached for, and so the fetcher can never be handed the one
	// that does not stamp.
	PeekCredentials CredentialResolver
	// HTTP is the client the D11 poll and the source probe ask GitHub with.
	// Nil means a 30s default. Injected so a test can stand a fake GitHub
	// behind it and read which requests carried a bearer -- and which were
	// never made.
	HTTP *http.Client
	// GitHubApp is the cluster's GitHub App (epic memql#4912). It is what
	// turns a grant into the installation token background work runs under,
	// what asks whether the app is installed on a repository at all, and what
	// reads the branch list and manifest summary the probe answers with.
	//
	// NIL MEANS THIS NODE HAS NO APP, and every path that needs one refuses by
	// name (github_app_not_configured) rather than falling through: a cluster
	// with no app offers the pasted-token path alone, and saying so is the
	// operator's answer rather than a person's error.
	GitHubApp *githubapp.Client
}

func (d *Deps) httpClient() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now().UTC()
}

func (d *Deps) log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// DeployRequest is one deploy or redeploy.
type DeployRequest struct {
	// Derived from the saved report by native background confirmation only.
	// Not accepted from a client and never substituted for per-build limits.
	confirmationTimeout time.Duration
	PackageId           string
	DeploymentId        string
	Actor               Actor
	// Confirmed is D12's always-present gate. A run arriving unconfirmed
	// parks at awaiting_confirm with the report on the row and returns; the
	// OS renders the report and calls again with Confirmed set. A REDEPLOY
	// sets it in one click, which is the same code path with the person's
	// answer already in hand.
	Confirmed bool
	// Placements maps a deployable name to where it goes, supplied at FIRST
	// deploy only (epic memql#4885, D8). Later deploys find the site through
	// (packageId, packageDeployableName) and never re-ask: a placement is
	// chosen once, and a later deploy of the same source keeps the same
	// addresses.
	Placements map[string]Placement
	// Automatic marks a run the source's own auto-deploy switch started
	// rather than a person (epic memql#4900, task memql#4903). On the REQUEST
	// rather than derived, because the only caller who can honestly answer is
	// the one that decided to start it -- and deliberately not readable from
	// the wire, so nothing a client sends can put a run in the timeline
	// marked as something nobody chose.
	Automatic bool
	// SandboxWeb routes web builds from the Deployables API to the review destination.
	SandboxWeb bool
	// FromDeploymentId retries an earlier run from the bytes it already
	// fetched (task memql#4902): the run re-analyses the same snapshot rather
	// than going back to the repository, so a Retry after a lost node deploys
	// exactly what the lost run was deploying -- not whatever the branch has
	// moved to since.
	FromDeploymentId string
}

// Placement is where one deployable goes on its first deploy (D8): the
// hostname its site is created at, the client it is FOR, and the client's own
// domain. The hostname is the only required part -- a placement naming
// neither of the other two is exactly the first deploy there was before them.
//
// The pipeline APPLIES the two optional parts itself, after the site exists,
// as the same two calls the page would make (updateSiteAccount and
// customDomainAdd) under the caller's own actor -- so the guards behind them
// decide exactly as they do from the page, and there is no client-side
// follow-up write for a closed window to lose.
type Placement struct {
	// Nil inherits manifest domains; an explicit empty list opts out for this run.
	Domains   []string
	Hostname  string
	AccountId string
	OwnDomain string
	// Skip leaves this deployable out of the run (memql#4930, epic
	// memql#4937). A PLACEMENT-TIME CHOICE, never a manifest one: the manifest
	// describes the SOFTWARE, and a repository that ships a storefront and a
	// starter SPA should not have to change to let somebody host only the
	// storefront.
	//
	// A skipped deployable is RECORDED, not omitted. The row's `deployables`
	// list promises one entry per manifest deployable, and a missing entry
	// reads as "nothing happened" where the truth is "you chose not to, and
	// nothing it already serves was touched". It reuses the same skipped
	// outcome shape a target the cluster does not offer produces, because a
	// reader asking "why is there no site for this" wants one answer shape,
	// not two.
	Skip bool
	// Target is which of the site's versions this run's build becomes
	// (memql#5601): the serving version, which is the default and what every
	// run did before the field existed, or the CANDIDATE, which writes
	// candidateRef and leaves bundleRef -- and so every visitor -- where it
	// was. A placement-time choice for skip's reason. Empty until
	// prepareDeployment reads it; an unknown value refuses the request before
	// a run opens, and a storefront refuses the candidate after analysis,
	// because a storefront has no candidate version (refuseUnservedCandidates).
	Target edge.Target
}

// DeployOutcome is what a run produced.
type DeployOutcome struct {
	DeploymentId string
	Status       string
	Report       *Report
	Deployables  []DeployableOutcome
	DslVersion   string
	// AwaitingConfirm is true when the run parked at the confirm gate. It is
	// reported separately from Status so a caller does not have to compare
	// against a string to learn that nothing is wrong.
	AwaitingConfirm bool
	// ConfirmReason says why an AUTO run parked instead of confirming itself
	// -- "this push changes what deploying would do", and the like. Empty for
	// a person's run, which parks because that is what the gate does.
	ConfirmReason string
	Problem       *Problem
	// BuiltOn is where this run's build happened, for the row (epic
	// memql#4900). One value for the run rather than one per app: a run
	// builds every app on one surface, and the pin keeps them on one node,
	// so the honest summary is the surface plus the node -- and the
	// per-deployable record rides on each outcome as well.
	BuiltOn BuiltOn
}

// recordBuiltOn keeps the run's build surface and the node it ran on.
//
// A REAL SURFACE OUTRANKS `prebuilt`, and the last non-empty node wins. That
// is the honest summary of a package whose apps are one committed tree and one
// that had to be built: the run built something, and it built it somewhere,
// and "prebuilt" alone would say it built nothing. Each app's own answer is on
// its outcome, which is where a per-app reading comes from.
func (o *DeployOutcome) recordBuiltOn(on BuiltOn) {
	if on.Surface == "" {
		return
	}
	if o.BuiltOn.Surface == "" || o.BuiltOn.Surface == SurfacePrebuilt {
		o.BuiltOn.Surface = on.Surface
	}
	if strings.TrimSpace(on.NodeId) != "" {
		o.BuiltOn.NodeId = on.NodeId
	}
}

// Deploy runs one deployment attempt to a terminal status, or parks it at the
// confirm gate.
//
// ===========================================================================
// THE WHOLE RUN IS ONE CALL ON ONE NODE, AND THAT IS A CHOICE
// ===========================================================================
// The design anticipated stage handoffs as row events with routing rules, and
// the multi-node rules that follow from that (explicit plumbing, an in-process
// hop test per handoff). This implementation does not need them: the stages
// advance inside this function, so there is no stage-to-stage hop to plumb and
// none to test.
//
// What that costs, stated rather than discovered: a node lost mid-deploy
// strands its row at a non-terminal status, and the row does not advance again
// on its own. What it left depends on the stage: before `rolling` every site is
// still serving what it was; at `rolling` the DSL pointer may have moved, and a
// package's own DSL can restart the bff running this very call; at `publishing`
// the run can stop between two sites. The recovery is the one the append-only
// rule already prescribes everywhere else: start a new attempt, which opens a
// new row and skips the roll when the pointer already matches (stageAndRoll).
//
// What IS cross-node is the READ, and it is not optional: every row written
// here is read in an OS window some other node is serving, which is what the
// broadcast routing rules carry (component/node/routing.go, asserted by
// TestPackageRowsReachABrowserOnAnotherNode). Without them the packages list
// is correct on load and frozen afterwards.
//
// It never panics a stage past its predecessor: each step either advances the
// row and continues, or closes the row and returns. The row IS the state
// machine's memory, which is what makes a stage idempotent under re-delivery --
// re-running a completed stage re-reads the same inputs and reaches the same
// answer, and re-running a TERMINAL row is refused by the append-only guard
// rather than by anything here.
//
// ===========================================================================
// A CONFIRMED RUN IS THE CLUSTER'S, AND THE CALL ONLY WAITS FOR IT
// ===========================================================================
// ctx is a stream's context when a person's browser made this call, so a missed
// websocket ping cancels it. That was the run's context until 2026-11-02, and it
// stopped builds that were going fine. Once somebody has said yes, the caller
// going away ends the wait and nothing else; startConfirmed says what the run
// keeps. Cancel is how a confirmed run is stopped (CancellableStage).
//
// An UNCONFIRMED run stays on ctx. Nobody has agreed to anything, it parks in
// moments, and StartAnalysis is there for a caller that wants it to outlive them.
func Deploy(ctx context.Context, d *Deps, req DeployRequest) (*DeployOutcome, error) {
	pkg, out, prepared, err := prepareDeployment(ctx, d, req)
	if err != nil {
		return nil, err
	}
	if !prepared.Confirmed {
		return executeDeployment(ctx, d, prepared, pkg, out)
	}
	accepted := *out
	finished := startConfirmed(ctx, d, prepared, pkg, out)
	select {
	case run := <-finished:
		return run.out, run.err
	case <-ctx.Done():
		// A copy, because the run goes on writing `out`. A caller with a deadline
		// reads this; it names the run to go and look at, and the error says the
		// run's result is not what it is holding.
		d.log().Info("packages: the caller stopped waiting for a confirmed run, which goes on",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, accepted.DeploymentId),
			"deployment", accepted.DeploymentId, "err", ctx.Err())
		return &accepted, ctx.Err()
	}
}

// StartAnalysis persists the run before returning its ID. Its lifetime is the
// cluster's, not the browser request's; Cancel is a durable flag another replica
// can write. A node lost mid-run is handled by the existing abandoned sweep.
func StartAnalysis(ctx context.Context, d *Deps, req DeployRequest) (*DeployOutcome, error) {
	if req.Confirmed || req.Automatic || req.DeploymentId != "" {
		return nil, fmt.Errorf("background analysis cannot confirm an existing deployment")
	}
	pkg, out, prepared, err := prepareDeployment(ctx, d, req)
	if err != nil {
		return nil, err
	}
	accepted := *out
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	go func() {
		defer cancel()
		_, _ = executeDeployment(runCtx, d, prepared, pkg, out)
	}()
	return &accepted, nil
}

func prepareDeployment(ctx context.Context, d *Deps, req DeployRequest) (map[string]any, *DeployOutcome, DeployRequest, error) {
	if req.Confirmed && strings.TrimSpace(req.DeploymentId) != "" {
		return prepareConfirmation(ctx, d, req, false)
	}
	return prepareDeploymentUnclaimed(ctx, d, req)
}

func prepareDeploymentUnclaimed(ctx context.Context, d *Deps, req DeployRequest) (map[string]any, *DeployOutcome, DeployRequest, error) {
	// THE PLACEMENTS ARE READ BEFORE ANYTHING IS OPENED. An unknown target is a
	// request this pipeline cannot honour in either direction -- reading it as
	// the serving version would put in front of the public a build somebody
	// asked to keep from them -- so it is refused before a run row exists.
	placements, err := placementTargets(req.Placements)
	if err != nil {
		return nil, nil, req, err
	}
	req.Placements = placements

	pkg, err := d.Store.packageById(ctx, req.PackageId)
	if err != nil {
		return nil, nil, req, err
	}
	if pkg == nil {
		// The composite tier returns zero rows for a package the caller may
		// not read, so "not found" and "not yours" are the same answer here
		// and the message must not claim to know which.
		return nil, nil, req, refuse(CodeSourceUnreadable,
			"no package %q is readable by this caller", req.PackageId)
	}

	deploymentId := strings.TrimSpace(req.DeploymentId)
	resumed, rerr := d.resumeParked(ctx, deploymentId, req.PackageId)
	if rerr != nil {
		return nil, nil, req, rerr
	}
	if deploymentId == "" {
		deploymentId = d.newId(packageDeploymentConcept)
	}
	ownerUserId := rowString(pkg, "ownerUserId")

	scope := scopeFrom(declaredNames(pkg), req.Placements)

	if resumed != nil {
		req.Automatic = req.Automatic || rowBool(resumed, "automatic")
		// A PARKED RUN'S CONFIRMATION IS THAT RUN, NOT A NEW ONE (memql#4954).
		// Re-stamp the scope, because the gate is where a person answers which
		// apps they meant: a compose gate opens with no placements at all and
		// closes with the skips somebody ticked, so a scope fixed at open
		// would have the run report progress on apps it was told not to build.
		//
		// AND THE TARGETS (memql#5601): an explicit target on this call wins,
		// an omitted one keeps what the run recorded at open, and the result is
		// re-stamped when it differs -- so a run opened as a candidate cannot
		// fall toward the serving version because the confirm left it out.
		recorded := rowStrings(resumed, "candidates")
		req.Placements = withRecordedCandidates(req.Placements, recorded)
		candidates := candidateNames(req.Placements)
		if len(scope) > 0 || !sameNames(candidates, recorded) {
			stamped := scope
			if len(stamped) == 0 {
				stamped = rowStrings(resumed, "scopedTo")
			}
			if serr := d.Store.recordScope(ctx, deploymentId, stamped, candidates); serr != nil {
				return nil, nil, req, serr
			}
		}
		// AND IT DEPLOYS ITS OWN BYTES. The parked run analysed a snapshot and
		// stored it; resuming re-reads that rather than fetching the source
		// again, which is what makes the report a person read at the gate a
		// description of what the click ships (memql#4955). An explicit
		// FromDeploymentId still wins -- it names a different run on purpose.
		if strings.TrimSpace(req.FromDeploymentId) == "" {
			switch {
			case rowString(resumed, "snapshotArtifactId") != "":
				req.FromDeploymentId = deploymentId
			case rowString(resumed, "fromDeploymentId") != "":
				// A RETRY THAT KEPT NO SNAPSHOT OF ITS OWN. Runs opened before
				// this change recorded none, so follow the chain to the run
				// they were retrying: the promise is about those bytes, and it
				// is better to refuse than to keep it silently wrong.
				req.FromDeploymentId = rowString(resumed, "fromDeploymentId")
			default:
				// NO SNAPSHOT ANYWHERE, so fetch. This is a parked run from
				// before snapshots were stored, or one whose store failed --
				// and its analysis was of the source as it then was, so
				// fetching is the nearest true thing. Refusing instead would
				// leave the run unconfirmable with no way forward but to
				// cancel it, which is a worse answer to a rarer problem. A
				// RETRY does not reach here: it takes the branch above and is
				// refused rather than quietly shipping other bytes.
			}
		}
	} else if err := d.openRun(ctx, &req, deploymentSeed{
		DeploymentId: deploymentId,
		PackageId:    req.PackageId,
		OwnerUserId:  ownerUserId,
		// THE ACCOUNT TIE RIDES ALONG WITH THE OWNER (memql#5303), off the
		// same package row the starting caller resolved under their own
		// actor, so the run's timeline is readable by the people the
		// package is. Empty for an untied package, and then not written.
		AccountId:        rowString(pkg, "accountId"),
		RequestedBy:      req.Actor.UserId,
		Automatic:        req.Automatic,
		NodeId:           selfNodeId(),
		ScopedTo:         scope,
		FromDeploymentId: strings.TrimSpace(req.FromDeploymentId),
		StartedAt:        d.now(),
	}); err != nil {
		return nil, nil, req, err
	}

	out := &DeployOutcome{DeploymentId: deploymentId, Status: StatusAnalyzing}

	return pkg, out, req, nil
}

func executeDeployment(ctx context.Context, d *Deps, req DeployRequest, pkg map[string]any, out *DeployOutcome) (*DeployOutcome, error) {
	deploymentId := out.DeploymentId

	// THE HEARTBEAT RUNS FOR THE LENGTH OF THE RUN (epic memql#4900, task
	// memql#4902). Started here rather than inside runDeploy so it covers
	// every exit from it -- the refusals, and the parked case below -- and
	// stopped before the row is closed, because a beat landing after a
	// terminal write is refused by the append-only guard and would log an
	// error about a rule that is working.
	//
	// THE CANCEL SIGNAL RIDES THE SAME LOOP (epic memql#4937, D3). The beat
	// re-reads the row's cancelRequested flag; the first time it is set, the
	// run's own context is cancelled -- which is what stops a build that is
	// mid-command -- and `cancelled` is latched so the next stage boundary
	// returns the refusal rather than whatever error the dying context
	// produced. The HEARTBEAT keeps its original ctx: it has to outlive the
	// cancellation in order to close the row.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var cancelled atomic.Bool
	stopHeartbeat := d.heartbeat(ctx, deploymentId, func() {
		cancelled.Store(true)
		cancelRun()
	})
	runErr := runDeploy(runCtx, d, req, pkg, out, &cancelled)
	stopHeartbeat()
	// Closing the row must survive whatever ended the run. A confirmed run's
	// budget can have run out, and an unconfirmed call stays on a stream that can
	// close; writing the terminal status under that dead context left the row for
	// the sweep, with the real error gone. This detaches bookkeeping only:
	// runDeploy has returned and its heartbeat stopped.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer finishCancel()
	if runErr == nil && out.AwaitingConfirm {
		runErr = finishParking(finishCtx, d, req, out)
	}

	if err := runErr; err != nil {
		var ref *Refusal
		status := StatusFailed
		problem := &Problem{Code: "deploy_failed", Message: err.Error(), Fatal: true}
		if errors.As(err, &ref) {
			status = StatusRefused
			problem = &Problem{Code: ref.Code, Message: ref.Detail, Scope: ref.Scope, Fatal: true}
			// A STOP IS NOT A REFUSAL, and it is not a failure. It gets its
			// own terminal status so the timeline can say "cancelled" -- see
			// StatusCancelled for why collapsing it into `failed` would
			// report somebody's own click back to them as a fault.
			if ref.Code == CodeDeploymentCancelled {
				status = StatusCancelled
			}
		}
		out.Status = status
		out.Problem = problem
		d.closeRun(finishCtx, deploymentId, out, problem)
		d.audit(finishCtx, req, out, err)
		return out, err
	}

	if out.AwaitingConfirm {
		// Parked, not finished. The row stays at awaiting_confirm and is
		// deliberately NOT closed: a terminal row accepts no further writes,
		// so closing here would make the person's confirmation land on a row
		// nothing could advance.
		d.audit(finishCtx, req, out, nil)
		return out, nil
	}

	out.Status = StatusSucceeded
	d.closeRun(finishCtx, deploymentId, out, nil)
	d.audit(finishCtx, req, out, nil)
	return out, nil
}

// packageDeploymentConcept is the concept every line of a run is ABOUT.
// Stamped through logger.Subject on each log call of a run (epic memql#4893),
// which is what lets the Deployables app's Logs section select a run's lines
// and a person follow one deployment through the store by its id.
const packageDeploymentConcept = "v1:platform:packageDeployment"

func (d *Deps) closeRun(ctx context.Context, deploymentId string, out *DeployOutcome, problem *Problem) {
	buildLog := ""
	for _, o := range out.Deployables {
		if o.Refusal != nil && strings.Contains(o.Refusal.Code, "build") {
			buildLog = o.Refusal.Message
		}
	}
	if err := d.Store.closeDeployment(ctx, deploymentClose{
		DeploymentId: deploymentId,
		Status:       out.Status,
		Deployables:  out.Deployables,
		DslVersion:   out.DslVersion,
		BuildLogTail: buildLog,
		BuiltOn:      out.BuiltOn,
		Error:        problem,
		FinishedAt:   d.now(),
	}); err != nil {
		// The run's own outcome is already decided; failing to record it is a
		// separate fault and must not overwrite what happened.
		d.log().Error("packages: could not close the deployment row",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, deploymentId),
			"deployment", deploymentId, "err", err)
	}
}

// runDeploy is the stage walk. Split out so Deploy owns exactly one thing --
// turning whatever this returns into a terminal row -- and every `return err`
// below lands in the same place.
func runDeploy(ctx context.Context, d *Deps, req DeployRequest, pkg map[string]any, out *DeployOutcome, cancelled *atomic.Bool) error {
	// checkCancelled is the stage boundary (epic memql#4937, D3). It reads the
	// latch the heartbeat sets rather than the row, so a boundary costs
	// nothing and cannot itself fail -- and it is checked BEFORE each stage
	// begins, never inside one, which is what makes "nothing was published" a
	// property of the shape rather than of the timing.
	checkCancelled := func() error {
		if req.Automatic {
			current, err := d.Store.packageById(ctx, req.PackageId)
			if err != nil {
				return err
			}
			if current == nil || !rowBool(current, "autoDeploy") || rowString(current, "status") != "active" {
				return refuse(CodeDeploymentCancelled, "automatic deployment was disabled before the publish/roll boundary; the serving version is unchanged")
			}
		}
		if cancelled != nil && cancelled.Load() {
			return refuse(CodeDeploymentCancelled,
				"this run was stopped before it %s. Nothing was published, and every site is still serving what it was serving.",
				"reached the point of no return")
		}
		return nil
	}

	if err := checkCancelled(); err != nil {
		return err
	}

	// ---- fetch ----
	snapshot, err := d.fetchFor(ctx, req, pkg)
	if err != nil {
		// A CANCEL LOOKS LIKE A FETCH FAILURE FROM HERE, because cancelling
		// the run's context is what aborts the request in flight. The latch
		// is the authority on which of the two happened, so it is consulted
		// before the fetch's own error is reported -- otherwise a person who
		// pressed Cancel is told their repository could not be read.
		if cerr := checkCancelled(); cerr != nil {
			return cerr
		}
		return err
	}
	defer snapshot.Close()

	if err := checkCancelled(); err != nil {
		return err
	}

	// ---- analyze ----
	rep, aerr := Analyze(snapshot.Tree, Options{
		SourceVersion: snapshot.Version,
		Limits:        d.Limits,
		Logger:        d.Logger,
		OwnDomains:    rowStrings(pkg, "dslDomains"),
	})
	out.Report = rep
	if rep != nil {
		rep.UpstreamBaseline = snapshot.UpstreamBaseline
	}
	if aerr == nil {
		repository := ""
		if rowString(pkg, "sourceKind") == "repo" {
			repository = rowString(pkg, "repoUrl")
		}
		aerr = validateAssetRepositories(rep, repository)
	}

	// WHETHER DEPLOYING WOULD CHANGE THE ACTIVE DSL (memql#5601), on the
	// report before it is recorded, so the confirm gate shows it and MemQL OS
	// can offer a candidate exactly where the confirm would accept one.
	d.recordDslChanges(ctx, snapshot, rep)

	snapshotArtifactId := d.storeSnapshot(ctx, req, out.DeploymentId, snapshot)
	if rerr := d.Store.recordReport(ctx, out.DeploymentId, rep, snapshotArtifactId); rerr != nil {
		d.log().Warn("packages: could not record the analysis report",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
			"deployment", out.DeploymentId, "err", rerr)
	}
	if aerr != nil {
		return aerr
	}
	if rep.Name != "" && rep.Name != rowString(pkg, "name") {
		if nerr := d.Store.recordPackageName(ctx, req.PackageId, rep.Name); nerr != nil {
			d.log().Warn("packages: could not record the manifest name",
				"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
				"deployment", out.DeploymentId, "err", nerr)
		}
	}

	// WHAT THE SOURCE DECLARES, recorded on the SOURCE.
	//
	// Written here, beside the manifest name and for the same reason: this is
	// the moment the tree was read, and both are facts about the tree rather
	// than about this run. Rewritten WHOLE on every analysis, because the
	// manifest is the authority on what the package contains -- an app deleted
	// upstream has to leave the list, and a merge would keep it forever.
	//
	// Before this, the only record of a declared deployable lived inside a
	// run's report, and a site row is written only for an app that actually
	// deployed. So an app somebody skipped at the confirm gate existed nowhere
	// a client could see it: absent from the list, and absent from its own
	// source's "apps it produces". A warning rather than a failure -- the
	// deploy is not less correct because a catalogue write did not land.
	if nerr := d.Store.recordPackageDeployables(ctx, req.PackageId, declaredFrom(rep)); nerr != nil {
		d.log().Warn("packages: could not record what the manifest declares",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
			"deployment", out.DeploymentId, "err", nerr)
	}

	// ---- the D9 contents gate, at deploy START ----
	//
	// Before any build and before any stage, which is the whole point: a
	// person without cluster-owner authority must not be able to make this
	// cluster fetch a tree, run its build, and only then be told no. The
	// answer depends on the package's CONTENTS, which is why it cannot be
	// asked before the analysis and must be asked immediately after it.
	if len(rep.DslDomains) > 0 && !req.Actor.MayDeployDsl {
		return refuse(CodeDslRequiresAuthoring,
			"this package ships MemQL DSL (%s), and deploying DSL changes what this whole cluster can do -- so it is owner or developer only. A package of web apps alone deploys under your own account.",
			describeDomains(rep.DslDomains))
	}

	if req.Automatic || req.SandboxWeb {
		// A webhook and a retry both enter here, after the source's actual
		// web deployables are known. Never carry a serving placement forward.
		if req.Placements == nil {
			req.Placements = make(map[string]Placement)
		}
		for _, dep := range rep.Deployables {
			switch dep.Kind {
			case KindSPA, KindStatic, KindStorefront:
				p := req.Placements[dep.Name]
				p.Target = edge.TargetCandidate
				req.Placements[dep.Name] = p
			}
		}
		candidates := candidateNames(req.Placements)
		if req.Automatic && len(candidates) == 0 {
			return fmt.Errorf("automatic deployment requires a web sandbox")
		}
		if err := d.Store.recordScope(ctx, out.DeploymentId, scopeFrom(declaredNames(pkg), req.Placements), candidates); err != nil {
			return err
		}
	}
	if err := d.refuseCandidateDslChange(ctx, snapshot, rep, req.Placements); err != nil {
		return err
	}

	// ---- confirm (D12) ----
	//
	// An AUTO run answers the gate itself when the plan has not changed
	// (epic memql#4900, task memql#4903). The gate is not skipped: the run
	// reaches it, the comparison happens here where the fresh report is in
	// hand, and anything but an exact match parks exactly as a person's
	// unconfirmed run does -- with the reason on the row, so the OS can say
	// why it stopped rather than only that it did.
	if !req.Confirmed {
		if req.Automatic {
			ok, why := d.autoConfirm(ctx, req, rep)
			if ok {
				d.log().Info("packages: an auto-deploy confirmed itself -- the plan is unchanged",
					"component", "packages.autodeploy",
					"package", req.PackageId, "deployment", out.DeploymentId)
			} else {
				out.AwaitingConfirm = true
				out.Status = StatusAwaitingConfirm
				out.ConfirmReason = why
				return nil
			}
		} else {
			out.AwaitingConfirm = true
			out.Status = StatusAwaitingConfirm
			return nil
		}
	}

	// ---- build ----
	if err := checkCancelled(); err != nil {
		return err
	}
	if err := d.Store.advance(ctx, out.DeploymentId, StatusBuilding); err != nil {
		return err
	}
	bundles, err := d.build(ctx, req, pkg, snapshot, rep, out)
	if err != nil {
		// The build is the long one, so it is the stage a cancel usually
		// lands in the middle of -- and cancelling the run's context is what
		// aborts the command. The latch decides which happened, so somebody
		// who pressed Cancel is not shown a build failure they did not cause.
		if cerr := checkCancelled(); cerr != nil {
			return cerr
		}
		return err
	}

	// ---- stage + roll (D5/D6), skipped entirely when there is no DSL ----
	//
	// The skip is the fast path the design promises: an SPA-only deploy, or
	// one whose DSL is byte-identical to what is already staged, restarts
	// nothing and lands in seconds. It is decided by CONTENT rather than by a
	// flag, so "unchanged" cannot drift from what is actually mounted.
	//
	// THE LAST CANCEL CHECKPOINT IS HERE, immediately before the roll, and
	// there is deliberately none after it: `stage DSL` writes the package's
	// MemQL into storage and `rolling` restarts this cluster onto it, so a run
	// stopped between the two leaves the cluster half-rolled -- the one
	// outcome worse than either finishing or not starting. CancellableStage
	// refuses the ASK from this status onward, so a person is told rather than
	// left watching a Cancel that will never be read.
	if err := checkCancelled(); err != nil {
		return err
	}

	dslStaged := false
	if len(rep.DslDomains) > 0 && len(candidateNames(req.Placements)) == 0 && !req.Automatic {
		dslVersion, staged, serr := d.stageAndRoll(ctx, snapshot, rep, out, req.PackageId, req.Actor.UserId)
		if serr != nil {
			return serr
		}
		out.DslVersion = dslVersion
		dslStaged = staged
		if !staged {
			d.log().Info("packages: DSL unchanged; stage and roll skipped",
				"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
				"deployment", out.DeploymentId)
		}
	}

	// ---- which DSL domains this package ships ----
	//
	// WRITTEN HERE AND NOWHERE EARLIER (design record 2026-10-29, D5). The bff
	// reads the list with the site on every call and opens an access code only
	// for a gate whose domain is in it, so a write that precedes a commitment is
	// a widening: at analysis, a run that was refused, parked at the confirm
	// gate or cancelled would already have changed which domains a package owns.
	// This is after the last cancel checkpoint, after the roll was requested (or
	// found unnecessary, or there is no DSL), and before any site is published.
	//
	// "AFTER THE ROLL" IS AFTER IT WAS ASKED FOR, NOT AFTER IT FINISHED. Roll
	// returns once the rollout is requested, so a node can still be restarting
	// onto the new DSL when this write lands. That cannot open a gate early, and
	// the reason is not this ordering: a gate resolves only on a node whose
	// registry holds it (component/memql/access_gate.go), a registry is built
	// when the node boots, and the list is the other half of the same test. A
	// node still on the old DSL has no entry for a gate the new DSL adds, however
	// soon the list names its domain; and a domain the new tree dropped leaves
	// the list while an old node still has its entry, which closes a gate early
	// rather than opening one.
	//
	// ONLY A RUN THAT CHANGES WHAT A VISITOR IS SERVED (writesDslDomains): one
	// that publishes a serving version, or that publishes nothing and carries DSL.
	// A run that publishes only candidates deploys nothing -- the check after the
	// publish says as much -- and leaves every visitor on the serving build, so it
	// leaves alone the list that build's gates were opened by. Written from a
	// candidate's tree it would close every access code when that tree ships no
	// DSL, and the gates of a domain the cluster still runs when it dropped one.
	//
	// FROM THIS RUN'S OWN REPORT, the tree this run staged. A package whose DSL
	// did not move, or that ships none, writes the list its report states: that
	// is how a source deployed before the field existed gets one, and how a
	// source that stopped shipping DSL closes the gates of what it used to ship.
	//
	// A warning rather than a failure, as declares and the deployed version are:
	// a package row that refuses bookkeeping (a historic one with no
	// organization refuses every such write) must not stop its sites deploying.
	// What it leaves is the previous list, which can close a gate and opens none
	// the live tree lacks.
	if !req.Automatic && writesDslDomains(rep, req.Placements, bundles) {
		if derr := d.Store.recordPackageDslDomains(ctx, req.PackageId, dslDomainsFrom(rep)); derr != nil {
			d.log().Warn("packages: could not record which DSL domains this package ships; its access gates stay as the previous list left them",
				"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
				"deployment", out.DeploymentId, "err", derr)
		}
		// A run that staged recorded its person before moving the pointer.
		if len(rep.DslDomains) > 0 && !dslStaged {
			d.fillDslDeployer(ctx, req.PackageId, req.Actor.UserId, rowString(pkg, "dslDeployedBy"))
		}
	} else {
		d.log().Info("packages: this run publishes no serving version, so the DSL domains this package ships are left as they were",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
			"deployment", out.DeploymentId)
	}

	// ---- seed the package's emails (email as code), never failing the run ----
	//
	// After the roll and the DSL domains, before the publish. A package with no
	// email/ folder never reaches here (seedsEmail), and deploys exactly as it
	// did before the stage existed; what the stage did is a line per file on
	// the run's report, a refusal included (email_seed.go). Only the stage's
	// own status write can stop the run, as every stage's can.
	if seedsEmail(rep, req.Placements, bundles) {
		if err := d.seedEmail(ctx, snapshot.Tree, pkg, rep, out); err != nil {
			return err
		}
	}

	// ---- publish ----
	if err := d.Store.advance(ctx, out.DeploymentId, StatusPublishing); err != nil {
		return err
	}
	outcomes, perr := d.publish(ctx, req, pkg, rep, bundles)
	out.Deployables = outcomes
	if perr != nil {
		return perr
	}

	// A RUN THAT ONLY PUBLISHED CANDIDATES DEPLOYED NOTHING (memql#5601).
	// deployedVersion is the source currently LIVE, and every visitor is
	// served exactly what they were before this run -- so it is not
	// recorded, and the auto-deploy feed goes on seeing the update as
	// unshipped, which it is.
	if candidatesOnly(outcomes) {
		return nil
	}

	// Compare with the observation at the ORIGINAL fetch, including across
	// confirmation and retry. A poll can lag a fresh fetch; a new observation
	// after that fetch must remain pending. Unknown old reports stay conservative.
	latest, latestErr := d.Store.packageById(ctx, req.PackageId)
	knownNow := rowString(latest, "latestKnownVersion")
	pending := latestErr != nil || (knownNow != "" && knownNow != snapshot.Version && (snapshot.UpstreamBaseline == nil || knownNow != *snapshot.UpstreamBaseline))
	if verr := d.Store.recordDeployedVersion(ctx, req.PackageId, snapshot.Version, pending); verr != nil {
		d.log().Warn("packages: could not record the deployed version",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
			"deployment", out.DeploymentId, "err", verr)
	}
	return nil
}

// resumeParked answers whether this call is the CONFIRMATION of a run already
// waiting at the gate (memql#4954).
//
// # The defect
//
// `handleDeploy` never passed a deployment id and `Deploy` minted one whenever
// it was empty, so EVERY call was a new run -- including `confirm: true`,
// which is supposed to answer the run already parked. After confirming, the
// source kept a row at `awaiting_confirm` nobody would ever answer: the list
// went on saying "a deploy is waiting for you" for a gate that had been
// answered, and the history showed a run that never resolved. The client said
// otherwise in as many words -- `DeployablePage.tsx` carried the comment "A
// PARKED RUN'S DEPLOY IS THE CONFIRMATION, not a new run", which was false.
//
// It was masked until memql#4956: the abandoned sweep closed the stale row 90
// seconds later, with `abandoned` and "this cluster lost the node that was
// running this deploy", which was untrue of it. Correcting the sweep made the
// leak visible.
//
// # Why only a PARKED row resumes
//
// A row at any other non-terminal status is a run in flight, and falling
// through to openDeployment is what keeps the append-only guard refusing it --
// which is the dedup two auto-deploy feeds noticing one push rely on
// (autodeploy.go composes a deterministic id for exactly that). Resuming there
// would turn "this run is already happening" into a second pipeline writing
// the same row. A terminal row is refused by the same guard, and should be.
//
// So: parked, and belonging to this package. Anything else opens a new run,
// exactly as before.
func (d *Deps) resumeParked(ctx context.Context, deploymentId, packageId string) (map[string]any, error) {
	if strings.TrimSpace(deploymentId) == "" {
		return nil, nil
	}
	row, err := d.Store.deploymentById(ctx, deploymentId)
	if err != nil {
		return nil, err
	}
	if row == nil {
		// Not readable, or not there. Either way this is not a resume, and
		// openDeployment's own answer is the right one.
		return nil, nil
	}
	if !sameShortId(rowString(row, "packageId"), packageId) {
		return nil, refuse(CodeSourceUnreadable,
			"deployment %q belongs to a different package", deploymentId)
	}
	if rowString(row, "status") != StatusAwaitingConfirm {
		return nil, nil
	}
	return row, nil
}

// declaredNames is what the package's last analysis said the source declares.
func declaredNames(pkg map[string]any) []string {
	raw, _ := pkg["declares"].([]any)
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := obj["name"].(string)
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// scopeFrom answers which deployables a run is FOR (memql#4953).
//
// The client already expresses scope -- a redeploy from a deployable's page
// sends every sibling `skip: true`, and the compose gate does the same when
// entered for one declared app -- and the answer was thrown away the moment
// the call returned. Nothing on the run recorded it, so every reader had to
// assume the source's newest run was about whatever it was looking at.
//
// SCOPE IS THE COMPLEMENT OF THE SKIPS, not the placements' own keys. A
// single-app redeploy names only the SIBLINGS it is skipping, so reading the
// map's keys would answer with everything this run is NOT for.
//
// EMPTY MEANS THE WHOLE SOURCE, and that is what makes the field safe to add
// to a live timeline: every row written before it has none, and a reader
// asking "is this run about my app" gets yes -- which is what those runs were.
// A run with nothing skipped is the same statement and is left empty rather
// than listing every declared name, so there is one spelling of it.
func scopeFrom(declared []string, placements map[string]Placement) []string {
	if len(placements) == 0 {
		return nil
	}
	var skipped int
	for _, p := range placements {
		if p.Skip {
			skipped++
		}
	}
	if skipped == 0 {
		return nil
	}
	// Prefer the manifest's own names and order, so the scope reads like the
	// report beside it. A package with no analysis yet declares nothing, and
	// the placements are then the only names there are.
	names := declared
	if len(names) == 0 {
		names = make([]string, 0, len(placements))
		for name := range placements {
			names = append(names, name)
		}
		sort.Strings(names)
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if placements[name].Skip {
			continue
		}
		out = append(out, name)
	}
	return out
}

// fetchFor gets the bytes this run deploys.
//
// A RETRY REUSES WHAT THE EARLIER RUN FETCHED (epic memql#4900, task
// memql#4902), and the reason is not saving a request. A run that was
// abandoned when its node died was deploying a particular commit; going back
// to the repository would deploy whatever the branch has moved to since, which
// is a different deploy wearing the word Retry. The button says "start the run
// that was lost again", so it starts THAT run again.
//
// An artifact-sourced package needs nothing special: its zip in the Library IS
// the snapshot, and re-reading it is byte-identical by construction.
func (d *Deps) fetchFor(ctx context.Context, req DeployRequest, pkg map[string]any) (*SourceSnapshot, error) {
	from := strings.TrimSpace(req.FromDeploymentId)
	if from == "" || rowString(pkg, "sourceKind") != "repo" {
		baseline := rowString(pkg, "latestKnownVersion")
		snapshot, err := d.fetch(ctx, pkg)
		if err == nil && snapshot != nil {
			snapshot.UpstreamBaseline = &baseline
		}
		return snapshot, err
	}
	prior, err := d.Store.deploymentById(ctx, from)
	if err != nil {
		return nil, err
	}
	if prior == nil {
		return nil, refuse(CodeSourceUnreadable,
			"no deployment %q is readable by this caller, so there is nothing to retry from", from)
	}
	if !sameShortId(rowString(prior, "packageId"), req.PackageId) {
		return nil, refuse(CodeSourceUnreadable, "deployment %q belongs to a different package", from)
	}
	ref := rowString(prior, "snapshotArtifactId")
	if ref == "" || d.Publisher == nil {
		return nil, refuse(CodeSnapshotUnavailable,
			"the run being retried kept no snapshot of its source, so this cluster cannot repeat it exactly. Deploy again to fetch the source fresh -- it will deploy whatever the source holds now.")
	}
	raw, rerr := d.Publisher.ReadSnapshot(ctx, ref)
	if rerr != nil {
		return nil, rerr
	}
	dir, mkErr := os.MkdirTemp("", "memql-package-retry-*")
	if mkErr != nil {
		return nil, mkErr
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	root, xerr := ExtractTarGz(bytes.NewReader(raw), dir, d.Limits)
	if xerr != nil {
		cleanup()
		return nil, xerr
	}
	var baseline *string
	if report := reportFromRow(prior); report != nil {
		baseline = report.UpstreamBaseline
	}
	return &SourceSnapshot{
		UpstreamBaseline: baseline,
		Tree:             os.DirFS(root),
		// The VERSION the earlier run recorded, not one derived from the
		// bytes: it is the same source, so it is the same version, and
		// deriving it again would risk two spellings of one commit.
		Version: rowString(prior, "sourceVersion"),
		// Bytes deliberately nil: the snapshot is already stored, and storing
		// it again would give one set of bytes two references. The reference
		// travels instead, so this run's row points at the same artifact.
		ArtifactId: ref,
		Root:       root,
		cleanup:    cleanup,
	}, nil
}

func (d *Deps) fetch(ctx context.Context, pkg map[string]any) (*SourceSnapshot, error) {
	switch rowString(pkg, "sourceKind") {
	case "repo":
		if err := d.validatePackageSourceConnection(ctx, pkg); err != nil {
			return nil, err
		}
		// The owner rides along with the credential NAME, because the name
		// is resolved under the owner's actor and not the caller's: a
		// cluster owner deploying a colleague's package fetches under the
		// colleague's credential, which is correct -- they are deploying that
		// package -- and a package naming somebody else's credential resolves
		// nothing.
		return d.Fetcher.FetchRepo(ctx, RepoSource{
			RepoUrl:      rowString(pkg, "repoUrl"),
			Ref:          rowString(pkg, "repoRef"),
			CredentialId: rowString(pkg, "credentialId"),
			OwnerUserId:  rowString(pkg, "ownerUserId"),
		}, d.Limits)
	case "artifact":
		return d.Fetcher.FetchArtifact(ctx, rowString(pkg, "artifactId"), d.Limits)
	default:
		return nil, refuse(CodeSourceUnreadable,
			"this package declares no source kind this cluster fetches")
	}
}

// storeSnapshot lands the fetched bytes as a content-addressed Library
// artifact (D8) and returns its id, or "" when there is nothing to store.
//
// A failure here is logged and swallowed: provenance is valuable and a deploy
// that works is more valuable, so the absence of a snapshot artifact costs the
// "re-analyse without refetching" shortcut and nothing else.
func (d *Deps) storeSnapshot(ctx context.Context, req DeployRequest, deploymentId string, s *SourceSnapshot) string {
	if s == nil {
		return ""
	}
	// ALREADY STORED. A retry and a resume both run against bytes the Library
	// holds, so this run's row points at the same content-addressed artifact
	// rather than at nothing (memql#4955). Storing them again would give one
	// snapshot two identities; recording none left the row unable to be
	// resumed or retried, which is how a retry-of-a-retry came to be refused
	// `snapshot_unavailable` for a snapshot that exists.
	if s.ArtifactId != "" {
		return s.ArtifactId
	}
	if len(s.Bytes) == 0 || d.Publisher == nil {
		return ""
	}
	id, err := d.Publisher.StoreSnapshot(ctx, req.PackageId, s.Version, s.Bytes)
	if err != nil {
		d.log().Warn("packages: could not store the source snapshot",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, deploymentId),
			"deployment", deploymentId, "package", req.PackageId, "err", err)
		return ""
	}
	return id
}

func (d *Deps) newId(concept string) string {
	if d.NewId != nil {
		return d.NewId(concept)
	}
	return newRowId(concept)
}

func describeDomains(domains []DslDomainReport) string {
	names := make([]string, 0, len(domains))
	for _, dd := range domains {
		names = append(names, dd.Domain)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// stageIndex reports where a status sits in the D6 order, or -1.
func stageIndex(status string) int {
	for i, s := range stageOrder {
		if s == status {
			return i
		}
	}
	return -1
}

// IsTerminal reports whether a deployment status accepts no further writes.
func IsTerminal(status string) bool {
	_, ok := packageDeploymentTerminalStatuses[strings.TrimSpace(status)]
	return ok
}

var packageDeploymentTerminalStatuses = map[string]struct{}{
	StatusSucceeded: {},
	StatusRefused:   {},
	StatusFailed:    {},
	StatusAbandoned: {},
	StatusCancelled: {},
}

// CancellableStage reports whether a run at this status can still be stopped
// (epic memql#4937, D3).
//
// THE LINE IS THE ROLL, and it is drawn by what is unsafe rather than by what
// is slow. `staging_dsl` writes the package's MemQL into storage and `rolling`
// restarts this cluster onto it; a run stopped between those two leaves the
// cluster half-rolled, which is the one outcome worse than either finishing or
// not starting. Everything before -- the fetch, the analysis, the confirm gate
// a person is already sitting at, and the build, where the minutes actually go
// -- has published nothing, so abandoning it leaves every site serving exactly
// what it was serving.
//
// A CLOSED LIST OF WHAT IS ALLOWED, rather than an exclusion of what is not: a
// status this function has never heard of is NOT cancellable, so a stage added
// later is safe by default and has to opt in deliberately.
func CancellableStage(status string) bool {
	switch strings.TrimSpace(status) {
	case StatusAnalyzing, StatusAwaitingConfirm, StatusBuilding:
		return true
	default:
		return false
	}
}

var _ = stageIndex
var _ fs.FS
var _ = fmt.Sprintf
