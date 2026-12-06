package packages

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/edge"
	"github.com/znasllc-io/memql/component/identity/githubapp"
	"github.com/znasllc-io/memql/component/memql"
)

// integrationName is the plug-in name. Spelled as a STRING LITERAL in
// RegisterPlugin below rather than as this constant, and that is not an
// oversight -- the taxonomy gate (module_taxonomy_test.go) finds every
// registration by scanning source for the literal, because a computed name
// could not be classified at PR time. TestPackagesRegistrationNameIsTheLiteral
// asserts the two still agree.
const integrationName = "packages"

// Integration exposes the package capabilities.
//
// IT LIVES IN component/, NOT integrations/, and the module graph is why. The
// pipeline publishes through component/edge's Publisher -- the same one POST
// /sites/{id}/bundles uses -- and component/edge is in the ROOT module, which
// already requires integrations. component/sitepublish moved here for exactly
// this reason (memql#4345), and module_taxonomy_test.go records it: importing
// edge from integrations makes the module graph a cycle, which go.work resolves
// and CI's module-boundaries lane does not.
//
// The design names integrations/packages/ as the location. This is the same
// package under the one constraint that location cannot satisfy.
type Integration struct {
	engine Engine
	logger *slog.Logger

	// workbench is the build surface (epic memql#4900, task memql#4901),
	// injected by app/ after both plug-ins are materialized rather than
	// resolved here -- this package holds a one-method Engine and has no way
	// to reach the integration registry, which is exactly the narrowness that
	// makes the pipeline testable with no cluster.
	//
	// NIL IS AN ANSWER. A node with no build surface keeps Deps.Builder nil,
	// and a package needing a build gets the typed refusal it has always got.
	workbench workbenchRunner
	// fleet is the same seam for the machine route (task memql#4904). Nil on
	// every node type that holds no worker streams, which is every one but
	// the agent.
	fleet Builder
	// githubApp answers the cluster's GitHub App at each operation, injected by
	// app/ for the reason workbench is: only app/ can see both this package
	// and the resolver that knows where the app comes from (the environment,
	// or the rows a cluster owner's registration wrote -- design record
	// 2026-09-20-github-app-setup, D2). Nil reads the environment alone.
	githubApp     func() githubapp.Config
	githubGrantDB func() *sql.DB

	depsOnce sync.Once
	deps     *Deps
	depsErr  error
}

// SetWorkbench installs the in-cluster build surface. Called once, from app/,
// before the first deploy; a later call is ignored because Deps is built once
// and a builder that changed under a running pipeline would make two halves of
// one deploy disagree about where they built.
func (i *Integration) SetWorkbench(runner workbenchRunner) {
	i.workbench = runner
}

// SetGitHubAppSource installs where the cluster's GitHub App comes from. Called
// once, from app/, before the first call that needs it; a later call is ignored
// for SetWorkbench's reason -- Deps is built once.
func (i *Integration) SetGitHubAppSource(source func() githubapp.Config) {
	i.githubApp = source
}

// SetFleetBuilder installs the machine route (task memql#4904).
func (i *Integration) SetFleetBuilder(b Builder) {
	i.fleet = b
}

// NewIntegration wires the engine handle. The factory is in init(); this
// constructor is what tests call with a stub engine.
func NewIntegration(engine Engine, logger *slog.Logger) *Integration {
	if logger == nil {
		logger = slog.Default()
	}
	return &Integration{engine: engine, logger: logger}
}

func init() {
	memql.RegisterPlugin("packages", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		return NewIntegration(pctx.Engine, pctx.Logger), nil
	})
}

// IntegrationName implements memql.IntegrationProvider.
func (i *Integration) IntegrationName() string { return integrationName }

// Capabilities implements memql.IntegrationProvider.
func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{Name: "directoryPage", Description: "Read ten authorized derived deployables or repository sources.", Handler: i.handleDirectoryPage},
		{Name: "campaigns", Description: "Inspect, export or import public campaign choices in memql-package.yaml.", Handler: i.handleCampaigns, ArgsSchema: map[string]string{"action": "string (required)", "manifest": "string", "accountId": "string", "organization": "string", "confirmed": "bool"}},
		{Name: "sourceRegister", Description: "Register or restore a repository source without changing its deployables.", Handler: i.handleSourceRegister, ArgsSchema: map[string]string{"name": "string (required)", "repoUrl": "string (required)", "repoRef": "string", "credentialId": "string (required)", "sourceConnectionId": "string (required)", "accountId": "string (required)", "autoDeploy": "bool"}},
		{Name: "sourceConnectionCreate", Description: "Save one personal GitHub installation binding, verified live under its grant.", Handler: i.handleSourceConnectionCreate, ArgsSchema: map[string]string{"credentialId": "string (required)", "installationId": "string (required)"}},
		{Name: "sourceConnectionRemove", Description: "Remove a saved installation binding without revoking its grant or deleting deployments.", Handler: i.handleSourceConnectionRemove, ArgsSchema: map[string]string{"connectionId": "string (required)"}},
		{Name: "sourceInstallations", Description: "Discover installations under a named personal GitHub grant, without listing repositories.", Handler: i.handleSourceInstallations, ArgsSchema: map[string]string{"credentialId": "string (required)"}},
		{Name: "validateSourceConnectionRepository", Description: "Validate a personal source binding and its live repository access before package persistence.", Handler: i.handleValidateSourceConnectionRepository, ArgsSchema: map[string]string{"connectionId": "string (required)", "credentialId": "string (required)", "repoUrl": "string (required)"}},
		{
			Name:        "analyze",
			Description: "Analyze a package source offline and return the report, without deploying anything (epic memql#4794, D12). Runs the same Init-grade gates strict boot runs, so 'this DSL would refuse boot' is an answer here rather than a crashlooping node later. Returns the section E report; a refusal carries a stable code.",
			Handler:     i.handleAnalyze,
			ArgsSchema: map[string]string{
				"packageId": "string (required) -- the v1:platform:package row to analyze",
			},
		},
		{
			Name:        "deploy",
			Description: "Run one deployment attempt for a package (epic memql#4794). Without confirm, the run parks at awaiting_confirm with the analysis report on the deployment row and nothing else happens; with confirm, it builds, stages, rolls and publishes in the D6 order. placements (epic memql#4885, D8) is per deployable name -- {hostname, accountId, ownDomain} -- read on a deployable's FIRST deploy only: the site is created at hostname with its authorized organization in the same write; accountId defaults to the package organization. A refused organization fails creation; optional domain-binding failures are recorded without failing publication. Returns {deploymentId, status, awaitingConfirm, deployables, report}.",
			Handler:     i.handleDeploy,
			ArgsSchema: map[string]string{
				"packageId":        "string (required) -- the package to deploy",
				"confirm":          "boolean -- pass true to proceed past the always-present confirm gate",
				"background":       "boolean -- return the accepted run ID immediately; analysis requires confirm:false and no deploymentId, confirmation requires confirm:true and a parked deploymentId with its saved report and snapshot. Client disconnection does not cancel accepted work; node loss can still abandon the attempt",
				"placements":       "object -- deployable name -> {hostname, accountId, ownDomain, skip, target}; hostname is required on a deployable's FIRST deploy unless skip is true, accountId defaults to the package organization and is persisted at creation, while ownDomain is applied after the site exists, and skip:true leaves that deployable out of the run entirely (memql#4930) -- recorded as skipped, with nothing built and nothing it already serves touched. target (memql#5601) is \"serving\" (the default) or \"candidate\": a candidate is published as the site's candidateRef, served only under a preview grant, with bundleRef and the public view untouched; a shopify_storefront has no candidate version and refuses it, and any other value refuses the request",
				"deploymentId":     "string -- confirm the readable PARKED run of this package under one shared database claim (memql#4954); a run that is not parked or belongs to another package refuses. Omit to start a new attempt",
				"fromDeploymentId": "string -- retry an earlier run from the bytes it already fetched (task memql#4902) rather than fetching the source again",
			},
		},
		{
			Name:        "rollback",
			Description: "Restore a package to a previous deployment's (dslVersion, site bundleRefs) tuple (epic memql#4794, D7). Executes the D6 order REVERSED -- publish back first, then the pointer back and a roll -- so the app and the schema never disagree in either direction. Refusals happen on the request, before anything moves; after that a caller that leaves ends only its wait, and the rollback goes on to its end under a ten-minute budget. How it ended is in the logs of the deployment it returned to and on the audit trail as package_rollback, with the real error, whoever is still connected.",
			Handler:     i.handleRollback,
			ArgsSchema: map[string]string{
				"packageId":    "string (required) -- the package to roll back",
				"deploymentId": "string (required) -- the earlier deployment whose state to restore",
			},
		},
		{
			Name:        "archiveSite",
			Description: "Archive a site after verifying the typed confirmation (epic memql#4794, D10). The label under the cluster's domain or the whole hostname both confirm.",
			Handler:     i.handleArchiveSite,
			ArgsSchema: map[string]string{
				"siteId":          "string (required)",
				"confirmHostname": "string (required) -- the site's address label (or its whole hostname), typed as confirmation",
			},
		},
		{
			Name:        "restoreSite",
			Description: "Bring an archived site back to disabled (epic memql#4794, D10).",
			Handler:     i.handleRestoreSite,
			ArgsSchema:  map[string]string{"siteId": "string (required)"},
		},
		{
			Name:        "deleteSite",
			Description: "Delete a deployable and RELEASE ITS NAME (epic memql#4937, D1). The fourth rung of the D10 lifecycle: refuses unless the site is archived or draft, verifies the typed hostname, walks every custom-domain binding to `removing`, disarms auto-deploy when this was the source's last live app, and stamps `deleted` LAST -- the field the cluster-wide uniqueness probe actually reads. Returns {siteId, hostname, domainsReleased, autoDeployDisarmed}.",
			Handler:     i.handleDeleteSite,
			ArgsSchema: map[string]string{
				"siteId":          "string (required)",
				"confirmHostname": "string (required) -- the site's address label (or its whole hostname), typed as confirmation",
			},
		},
		{
			Name:        "cancelDeployment",
			Description: "Ask a running deployment to stop (epic memql#4937, D3). Flags the row and ends nothing -- the node running the attempt closes it `cancelled` at its next stage boundary. Refuses a terminal run, and refuses one at or past staging_dsl. Returns {deploymentId, status, cancelRequested}.",
			Handler:     i.handleCancelDeployment,
			ArgsSchema: map[string]string{
				"packageId":    "string (required)",
				"deploymentId": "string (required) -- the run to stop",
			},
		},
		{
			Name:        "archivePackage",
			Description: "Archive a source and DEACTIVATE every app it produced (2026-09-05 design, D3). Verifies the typed name, then for each app the source deployed -- live ones included -- walks its custom domains to `removing` and stamps its site deleted, so every address comes free; puts every declared app on the source's off-list; disarms auto-deploy when it was armed; and archives the package LAST, so a failure part-way leaves a source that is still active and still says what happened. Returns {packageId, name, status, releasedSites, deactivated}.",
			Handler:     i.handleArchivePackage,
			ArgsSchema: map[string]string{
				"packageId":   "string (required)",
				"confirmName": "string (required) -- the package's own name, typed as confirmation",
			},
		},
		{
			Name:        "deactivateDeployable",
			Description: "Deactivate ONE app of a source (2026-09-05 design, D2): release its custom domains, delete its site so its address comes free, disarm the source's auto-deploy when this was its last app, and put the name on the source's off-list so it is listed inactive and built by no run. Offered from any state the app is in, live included -- the typed confirmation is what stands between a person and an app going offline. An app the source declares and never deployed only lands on the off-list. Returns {packageId, deployableName, siteId, hostname, domainsReleased, autoDeployDisarmed}.",
			Handler:     i.handleDeactivateDeployable,
			ArgsSchema: map[string]string{
				"packageId":      "string (required)",
				"deployableName": "string (required) -- the manifest name of the app to deactivate",
				"confirmName":    "string (required) -- that same name, typed as confirmation",
			},
		},
		{
			Name:        "noteUpstreamFromWebhook",
			Description: "Match a verified inbound webhook delivery to the packages tracking that repository and record the version it announced (epic memql#4794, D11). Refuses a call without internal origin before reading anything; reads the source, the body and the signature verdict from the staged row, and notes nothing from an unverified one. Writes latestKnownVersion and updateAvailable; an armed auto-deploy source then starts its automatic run. A delivery matching no package is a no-op.",
			Handler:     i.handleNoteUpstreamFromWebhook,
			ArgsSchema: map[string]string{
				"inboundRequestId": "string (required) -- the staged v1:platform:inboundRequest row; its source, body and signature verdict are read from the row",
			},
		},
		{
			Name:        "pollUpstream",
			Description: "Walk every repo-sourced package and record any upstream that moved (epic memql#4794, D11). The polling fallback for clusters no webhook reaches. Writes only latestKnownVersion and updateAvailable, and only where something changed.",
			Handler:     i.handlePollUpstream,
			ArgsSchema:  map[string]string{},
		},
		{
			Name:        "reconcileDeployedVersion",
			Description: "Decide a source's deployed version again after one of its apps changed (design record 2026-12-06, promoted candidate as deployed version). Only the shipped automation reaches it: a call without internal origin is refused before anything is read. Reads the package, its runs and its sites as the deployment, under the package's deployed-version lock, and writes deployedVersion and updateAvailable only when they differ: the version is the newest succeeded run whose every published app, serving or candidate, is what its site serves or was moved on by a newer run. Returns {siteId, packageId, decided, deployedVersion, updateAvailable, written}.",
			Handler:     i.handleReconcileDeployedVersion,
			ArgsSchema: map[string]string{
				"packageId": "string (required) -- the package the changed site names; nothing else is read from the call",
				"siteId":    "string -- the site that changed, for the log line",
			},
		},
		{
			Name:        "sweepAbandoned",
			Description: "Close every run that stopped saying it was alive (epic memql#4900, task memql#4902). A run whose heartbeatAt is older than MEMQL_PACKAGES_ABANDONED_AFTER_SECONDS is closed with the terminal status 'abandoned' and a typed error naming the node that was running it and when it was last heard; a run that is merely slow is untouched. NEVER writes 'failed' or claims a lost node: this sweep can name neither, and the error says what the stage the run reached can have changed. Returns {checked, abandoned}.",
			Handler:     i.handleSweepAbandoned,
			ArgsSchema:  map[string]string{},
		},
		{
			Name:        "setAutoDeploy",
			Description: "Turn a source's auto-deploy switch on or off (epic memql#4900, task memql#4903). Runs the owned setPackageAutoDeploy mutation under the CALLER's actor, so the write guard admits the source's owner or a cluster owner and nobody else. Returns {packageId, autoDeploy}.",
			Handler:     i.handleSetAutoDeploy,
			ArgsSchema: map[string]string{
				"packageId":  "string (required) -- the v1:platform:package row to switch",
				"autoDeploy": "boolean (required) -- true arms it; false restores the click",
			},
		},
		{
			Name:        "restorePackage",
			Description: "Bring an archived package back to active (epic memql#4794, D10).",
			Handler:     i.handleRestorePackage,
			ArgsSchema:  map[string]string{"packageId": "string (required)"},
		},
		{
			Name:        "sourceCredentialCreate",
			Description: "Store a personal source credential (epic memql#4885, D10). The token crosses the wire once, inside this call, is sealed under MEMQL_MASTER_KEY on this node, and lands on a v1:platform:sourceCredential row owned by the caller; it appears in no row, log line or reply. Only github.com is admitted as a host today. Returns {credentialId, fingerprint}.",
			Handler:     i.handleSourceCredentialCreate,
			ArgsSchema: map[string]string{
				"host":  "string (required) -- github.com is the only host admitted today",
				"label": "string (required) -- the person's own name for the credential",
				"token": "string (required) -- the access token; read once, sealed, never echoed",
			},
		},
		{
			Name:        "sourceCredentialRevoke",
			Description: "Revoke one of the caller's source credentials (epic memql#4885, D10). Flips status and stamps revokedAt through the owned mutation, so the write guard admits the row's owner (or a cluster owner) and nobody else; the row is kept as history. Returns {credentialId, status}.",
			Handler:     i.handleSourceCredentialRevoke,
			ArgsSchema:  map[string]string{"credentialId": "string (required)"},
		},
		{
			Name:        "sourceProbe",
			Description: "Ask whether this cluster can read a repository before a source is committed to (epic memql#4885, D11). Parses the URL, resolves the named credential under the CALLER's actor the way a fetch does, asks GitHub for the repository, and answers {host, reachable, private, defaultBranch, reason} where reason is exactly one of ok, not_found_or_private, credential_cannot_see_it, credential_not_found, credential_revoked, source_host_unsupported, rate_limited -- a typed reason, never the API's own body. Writes nothing and stamps nothing, not even lastUsedAt. A GitHub this cluster cannot reach is an error, not a reason.",
			Handler:     i.handleSourceProbe,
			ArgsSchema: map[string]string{
				"repoUrl":      "string (required) -- the repository URL as typed",
				"connectionId": "string -- a saved installation binding of the caller",
				"credentialId": "string -- one of the caller's v1:platform:sourceCredential rows to probe under; empty probes anonymously",
			},
		},
		{
			Name:        "sourceRepositories",
			Description: "List the repositories the caller's GitHub App grant can reach (epic memql#4912, C7). Resolves the caller's active grant -- or the one named by credentialId -- reads its installations LIVE from GitHub and walks each one's repositories, and answers {repositories, installations, pending, nextPage, reason}. Every refusal is a typed reason rather than an error, so the picker renders in place: github_app_not_configured (this cluster has no app, so only the token path is offered), credential_not_found (no grant, or not the caller's), credential_revoked, reconnect_required, rate_limited. Writes nothing except the grant's own installation ids, refreshed from what it just read.",
			Handler:     i.handleSourceRepositories,
			ArgsSchema: map[string]string{
				"connectionId": "string -- a saved installation binding of the caller",
				"credentialId": "string -- a github_app grant of the caller's; empty resolves their active grant",
				"page":         "int -- 1-based page through each installation's repositories, 100 per page; 0 means the first",
			},
		},
		{
			Name:        "artifactProbe",
			Description: "Ask what kind of tree a zip in the caller's Library is (epic memql#4885, D11). Opens it through the same fetch a deploy uses -- the caller's bytes, OpenZip under the packages limits -- and answers {isPackage, isBuiltSite, fileCount, totalBytes}: isPackage when memql-package.yaml sits at the root, isBuiltSite when index.html does and there is no manifest, neither otherwise. Writes nothing.",
			Handler:     i.handleArtifactProbe,
			ArgsSchema: map[string]string{
				"artifactId": "string (required) -- the v1:library:artifact index row of the zip",
			},
		},
	}
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (i *Integration) handleAnalyze(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageId := strings.TrimSpace(stringArg(args, "packageId"))
	if packageId == "" {
		return nil, refuse(CodeSourceUnreadable, "packageId is required")
	}
	pkg, err := deps.Store.packageById(ctx, packageId)
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, refuse(CodeSourceUnreadable, "no package %q is readable by this caller", packageId)
	}
	snapshot, ferr := deps.fetch(ctx, pkg)
	if ferr != nil {
		return nil, ferr
	}
	defer snapshot.Close()

	rep, aerr := Analyze(snapshot.Tree, Options{SourceVersion: snapshot.Version, Limits: deps.Limits, Logger: i.logger, OwnDomains: rowStrings(pkg, "dslDomains")})
	if aerr == nil {
		repository := ""
		if rowString(pkg, "sourceKind") == "repo" {
			repository = rowString(pkg, "repoUrl")
		}
		aerr = validateAssetRepositories(rep, repository)
	}
	return resultNode(map[string]any{"report": rep, "ok": rep.OK}), aerr
}

func (i *Integration) handleDeploy(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	// A TARGET OF THE WRONG TYPE IS REFUSED HERE, before anything opens
	// (memql#5601). placementsArg reads it with stringArg, which answers ""
	// for a non-string, and "" is the serving version -- so `target: true`
	// would otherwise publish to every visitor a build its sender meant as a
	// candidate.
	if err := placementTargetTypes(args, "placements"); err != nil {
		return nil, err
	}
	deploy := Deploy
	if boolArg(args, "background") {
		deploy = StartAnalysis
		if boolArg(args, "confirm") {
			deploy = StartConfirmation
		}
	}
	out, derr := deploy(ctx, deps, DeployRequest{
		SandboxWeb: true,
		PackageId:  strings.TrimSpace(stringArg(args, "packageId")),
		Actor:      actorFromContext(ctx),
		Confirmed:  boolArg(args, "confirm"),
		// THE RUN THIS CALL IS ABOUT, when it is about one already open
		// (memql#4954). It was never read, and Deploy mints an id whenever
		// this is empty, so every call was a new run -- the confirm of a
		// parked run included, which left that run parked forever.
		DeploymentId: strings.TrimSpace(stringArg(args, "deploymentId")),
		Placements:   placementsArg(args, "placements"),
		// `automatic` is NOT read from the args and there is no argument for
		// it. "A person did this" is what a call over the wire means, and a
		// caller able to claim otherwise could put a run in the timeline
		// marked as something nobody chose.
		FromDeploymentId: strings.TrimSpace(stringArg(args, "fromDeploymentId")),
	})
	if out == nil {
		return nil, derr
	}
	return resultNode(map[string]any{
		"deploymentId":    out.DeploymentId,
		"status":          out.Status,
		"awaitingConfirm": out.AwaitingConfirm,
		"deployables":     out.Deployables,
		"report":          out.Report,
	}), derr
}

func (i *Integration) handleRollback(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	res, rerr := Rollback(ctx, deps, RollbackRequest{
		PackageId:    strings.TrimSpace(stringArg(args, "packageId")),
		DeploymentId: strings.TrimSpace(stringArg(args, "deploymentId")),
		Actor:        actorFromContext(ctx),
	})
	return resultNode(map[string]any{"restored": res}), rerr
}

func (i *Integration) handleArchiveSite(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	siteId := strings.TrimSpace(stringArg(args, "siteId"))
	site, err := deps.Store.siteById(ctx, siteId)
	if err != nil {
		return nil, err
	}
	if site == nil {
		return nil, refuse(CodeSourceUnreadable, "no site %q is readable by this caller", siteId)
	}
	hostname := rowString(site, "hostname")
	if !confirmationMatches(stringArg(args, "confirmHostname"), hostname) {
		return nil, refuse("archive_confirmation_mismatch",
			"that is not this deployable's name. Type %q exactly to archive it.", confirmationWord(hostname))
	}
	// The disable-first rule and the systemOwned exemption are NOT checked
	// here. They are the write guard's, beside executeWrite, so they hold for
	// every writer rather than only for callers who came through this door.
	if err := requireSiteRowAction(ctx, deps.Store, site, "retire"); err != nil {
		return nil, err
	}
	if err := deps.Store.setSiteStatus(ctx, siteId, siteStatusArchived); err != nil {
		return nil, err
	}
	return resultNode(map[string]any{"siteId": siteId, "hostname": hostname, "status": siteStatusArchived}), nil
}

func (i *Integration) handleRestoreSite(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	siteId := strings.TrimSpace(stringArg(args, "siteId"))
	site, err := deps.Store.siteById(ctx, siteId)
	if err != nil {
		return nil, err
	}
	if err := requireSiteRowAction(ctx, deps.Store, site, "retire"); err != nil {
		return nil, err
	}
	if err := deps.Store.setSiteStatus(ctx, siteId, siteStatusDisabled); err != nil {
		return nil, err
	}
	return resultNode(map[string]any{"siteId": siteId, "status": siteStatusDisabled}), nil
}

// handleDeleteSite is the fourth and last rung of the D10 lifecycle (epic
// memql#4937, D1): the one act that RELEASES A HOSTNAME.
//
// # Why a capability rather than the deleteSite mutation
//
// `deleteSite` has existed since memql#3717 and stamps one field. What it does
// not do is any of the cascade below -- and a client that reached the mutation
// directly would free the name while the site's custom domains stayed `live`,
// with the Ingress and Certificate still applied and the hostname still
// claimed against v1:platform:customDomain. That is the exact half-deleted
// state this epic exists to remove, so the cascade has to be ONE decision made
// in ONE place.
//
// # The order is the design, not an implementation detail
//
// The site row is stamped LAST. A failure part-way therefore leaves a
// deployable that is still findable and still says what state it is in, rather
// than an invisible row holding a name nobody can reclaim and nobody can see.
// The reverse order fails the other way, and fails silently.
//
// # What each refusal is protecting
//
//   - Not archived or draft: delete runs only from the two states nothing is
//     served from. The sentence names the next step, because "pause it first"
//     is the whole answer rather than a scolding.
//   - Typed hostname mismatch: verified here, server-side, for the reason
//     siteArchive's is -- a confirmation a client could skip is not one.
//   - systemOwned: refused here so the sentence names the reason. The write
//     guard beside executeWrite refuses it again whoever asks, which is what
//     makes it true rather than presentational.
func (i *Integration) handleDeleteSite(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	siteId := strings.TrimSpace(stringArg(args, "siteId"))

	// UNDER THE CALLER'S OWN ACTOR. siteById carries v1:platform:site's
	// composite tier, so somebody who cannot read the deployable resolves zero
	// rows and is refused by name here -- before a domain comes down.
	site, err := deps.Store.siteById(ctx, siteId)
	if err != nil {
		return nil, err
	}
	if site == nil {
		return nil, refuse(CodeSourceUnreadable, "no deployable %q is readable by this caller", siteId)
	}

	hostname := rowString(site, "hostname")
	status := rowString(site, "status")

	if rowBool(site, "systemOwned") {
		return nil, refuse(CodeSiteSystemOwned,
			"%q is one of this cluster's own surfaces. It is re-seeded at every boot, so deleting it would leave nobody a way in until the next restart.",
			hostname)
	}
	if status != siteStatusArchived && status != siteStatusDraft {
		return nil, refuse(CodeSiteNotDeletable,
			"this deployable is %q, and deleting is only possible from %q or %q -- the two states nothing is served from. Pause it, then archive it, then delete it.",
			status, siteStatusArchived, siteStatusDraft)
	}
	if !confirmationMatches(stringArg(args, "confirmHostname"), hostname) {
		return nil, refuse(CodeDeleteConfirmationMismatch,
			"that is not this deployable's name. Type %q exactly to delete it.", confirmationWord(hostname))
	}

	// 1. The domains, so the hostname stops resolving at this write rather
	//    than at the Ingress deletion, and the client's own names come free.
	if err := requireSiteRowAction(ctx, deps.Store, site, "retire"); err != nil {
		return nil, err
	}
	domainsReleased, err := deps.Store.releaseDomainsForSite(ctx, siteId)
	if err != nil {
		return nil, err
	}

	// 2. Auto-deploy, when this was the source's last app that could serve. A
	//    source whose apps are all gone should stop fetching on a timer.
	autoDeployDisarmed := false
	if packageId := rowString(site, "packageId"); packageId != "" {
		last, lerr := i.wasLastServableApp(ctx, deps, packageId, siteId)
		if lerr != nil {
			return nil, lerr
		}
		if last {
			if aerr := deps.Store.disarmAutoDeployAfterRetire(ctx, packageId); aerr != nil {
				return nil, aerr
			}
			autoDeployDisarmed = true
		}
	}

	// 3. The site, LAST. The hostname is free at this instant.
	if derr := deps.Store.deleteSite(ctx, siteId); derr != nil {
		return nil, derr
	}

	return resultNode(map[string]any{
		"siteId":             siteId,
		"hostname":           hostname,
		"domainsReleased":    domainsReleased,
		"autoDeployDisarmed": autoDeployDisarmed,
	}), nil
}

// wasLastServableApp reports whether siteId is the only app of its package
// that is not already archived or deleted.
//
// It reads the package's sites under the CALLER's actor, which is the honest
// scope: a caller who cannot see a sibling cannot conclude anything about it,
// and the conservative answer -- leaving auto-deploy armed -- costs a poll
// rather than a wrong write to somebody else's source.
func (i *Integration) wasLastServableApp(ctx context.Context, deps *Deps, packageId, siteId string) (bool, error) {
	sites, err := deps.Store.sitesForPackage(ctx, packageId)
	if err != nil {
		return false, err
	}
	for _, s := range sites {
		if rowString(s, "id") == siteId {
			continue
		}
		if rowBool(s, "deleted") {
			continue
		}
		if rowString(s, "status") != siteStatusArchived {
			return false, nil
		}
	}
	return true, nil
}

// handleCancelDeployment records that somebody asked a run to stop (epic
// memql#4937, D3).
//
// IT FLAGS THE ROW AND ENDS NOTHING, which is the whole shape. The node
// running the attempt is the only writer that closes it, so the timeline can
// never claim a run stopped while its build is still running on a workbench
// somewhere -- and the two statements would be indistinguishable afterwards.
//
// THE LAST CANCELLABLE POINT IS IMMEDIATELY BEFORE THE ROLL. From
// `staging_dsl` on, a roll restarts the cluster onto staged MemQL, and
// stopping half way through is the one outcome worse than either finishing or
// not starting. That is refused HERE, so a person is told rather than handed a
// flag nothing will ever read.
func (i *Integration) handleCancelDeployment(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	deploymentId := strings.TrimSpace(stringArg(args, "deploymentId"))
	run, err := deps.Store.deploymentById(memql.ContextWithFreshRead(ctx), deploymentId)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, refuse(CodeSourceUnreadable, "no deployment %q is readable by this caller", deploymentId)
	}
	var result []memorynodes.MemoryNode
	err = deps.Store.withDeploymentOpeningGate(ctx, rowString(run, "packageId"), func(ctx context.Context) error {
		var err error
		result, err = cancelDeploymentLocked(memql.ContextWithFreshRead(ctx), deps, args)
		return err
	})
	return result, err
}

// Re-read after taking the same gate used by confirmation. A Cancel that saw
// a parked row must not close it after another replica has started its runner.
func cancelDeploymentLocked(ctx context.Context, deps *Deps, args map[string]any) ([]memorynodes.MemoryNode, error) {
	deploymentId := strings.TrimSpace(stringArg(args, "deploymentId"))

	run, err := deps.Store.deploymentById(ctx, deploymentId)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, refuse(CodeSourceUnreadable, "no deployment %q is readable by this caller", deploymentId)
	}
	// THE PACKAGE WAS DECLARED AND NEVER READ. Its ArgsSchema has named
	// `packageId` since this capability shipped and nothing looked at it, so a
	// caller could stop any run of any source it can read by naming its id
	// alone. That is exactly how a Cancel on one deployable's page came to
	// kill a sibling's deploy (memql#4953): the page took `run` from the
	// SOURCE's newest run and passed that id here, and nothing on either side
	// could tell that the run and the page were about different apps.
	//
	// The client's reading is fixed at its source -- a run now records its own
	// scope -- and this is the second half rather than a substitute for it: a
	// declared argument that decides nothing is worse than no argument,
	// because it reads as a check.
	if want := strings.TrimSpace(stringArg(args, "packageId")); want != "" {
		if !sameShortId(rowString(run, "packageId"), want) {
			return nil, refuse(CodeSourceUnreadable,
				"deployment %q belongs to a different source, so it is not this one's to stop", deploymentId)
		}
	}

	status := rowString(run, "status")
	if IsTerminal(status) {
		return nil, refuse(CodeDeploymentNotCancellable,
			"this run already finished (%s), so there is nothing to stop.", status)
	}
	if !CancellableStage(status) {
		return nil, refuse(CodeDeploymentNotCancellable,
			"this run is %q and is past the point where stopping is safe: the roll restarts this cluster onto the staged MemQL, and stopping half way through would leave it half-rolled. It will finish on its own.",
			status)
	}

	// Flag first, then re-read. The pipeline also checks after parking, so a
	// cancellation racing the final analysis write cannot be left unread.
	if cerr := deps.Store.requestDeploymentCancel(ctx, deploymentId); cerr != nil {
		return nil, cerr
	}
	latest, rerr := deps.Store.deploymentById(ctx, deploymentId)
	if rerr != nil {
		return nil, rerr
	}
	if latest != nil {
		status = rowString(latest, "status")
	}

	// A PARKED RUN HAS NO PROCESS, so nothing would ever read the flag.
	//
	// This is the one place the "only the running node closes the row" rule
	// does not apply, and it does not apply because its premise is false: a
	// run at awaiting_confirm returned from the pipeline and is sitting on the
	// row waiting for somebody's answer. Flagging it would leave it
	// non-terminal until the abandoned sweep eventually closed it as a LOST
	// run -- which would blame the cluster for a person's decision. So the
	// capability closes it here, and `cancelled` is the honest word for it.
	if status == StatusAwaitingConfirm {
		if cerr := deps.Store.closeDeployment(ctx, deploymentClose{
			DeploymentId: deploymentId,
			Status:       StatusCancelled,
			Deployables:  nil,
			Error: &Problem{
				Code:    CodeDeploymentCancelled,
				Message: "This deploy was waiting for you and you stopped it. Nothing was built and nothing was published.",
				Fatal:   true,
			},
			FinishedAt: deps.now(),
		}); cerr != nil {
			return nil, cerr
		}
		return resultNode(map[string]any{
			"deploymentId":    deploymentId,
			"status":          StatusCancelled,
			"cancelRequested": true,
		}), nil
	}

	return resultNode(map[string]any{
		"deploymentId":    deploymentId,
		"status":          status,
		"cancelRequested": true,
	}), nil
}

func (i *Integration) handleArchivePackage(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageId := strings.TrimSpace(stringArg(args, "packageId"))
	pkg, err := deps.Store.packageById(ctx, packageId)
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, refuse(CodeSourceUnreadable, "no package %q is readable by this caller", packageId)
	}
	name := rowString(pkg, "name")
	if strings.TrimSpace(stringArg(args, "confirmName")) != name {
		return nil, refuse("archive_confirmation_mismatch",
			"that is not this package's name. Type %q exactly to archive it.", name)
	}

	// ARCHIVING A SOURCE DEACTIVATES EVERY APP IT PRODUCED (design D3 of
	// 2026-09-05-deployables-states-activation-and-source-archive-design.md).
	//
	// The cascade used to ARCHIVE each site, and an archived site holds its
	// hostname: the cluster-wide uniqueness probe reads `deleted` alone
	// (platform_site_hostname_policy.go). So an archived source went on
	// claiming every address it had ever been given, and a source added again
	// could not take them back -- the defect the owner reported.
	//
	// A source's apps are REPRODUCIBLE from the source, which is what makes
	// tearing them down the right archive for a source and the wrong one for
	// a standalone deployable (whose bundle is its only copy; its archive
	// keeps the name and Delete releases it). Each app here is deactivated
	// exactly as its own Deactivate would: domains released first, so the
	// hostname stops resolving at that write; the site stamped deleted, which
	// is the write that frees the name; and every declared name on the
	// off-list, so a restored source comes back with nothing deploying itself.
	//
	// A LIVE app is torn down like any other. The refusal that used to stand
	// here (package_has_active_deployables) is retired: the owner decided the
	// warning belongs in the confirmation, which names the live addresses.
	//
	// The package flips LAST, so a failure part-way leaves a source that is
	// still active and whose page still says what happened.
	sites, err := deps.Store.sitesForPackage(ctx, packageId)
	if err != nil {
		return nil, err
	}
	var released []string
	for _, s := range sites {
		if err := requireSiteRowAction(ctx, deps.Store, s, "retire"); err != nil {
			return nil, err
		}
		if rowBool(s, "systemOwned") {
			return nil, refuse(CodeSiteSystemOwned,
				"%q is one of this cluster's own surfaces and cannot be torn down by archiving a source.",
				rowString(s, "hostname"))
		}
	}
	for _, s := range sites {
		siteId := rowString(s, "id")
		if _, rerr := deps.Store.releaseDomainsForSite(ctx, siteId); rerr != nil {
			return nil, rerr
		}
		if derr := deps.Store.deleteSite(ctx, siteId); derr != nil {
			return nil, derr
		}
		released = append(released, rowString(s, "hostname"))
	}

	deactivated := declaredNames(pkg)
	if err := deps.Store.disableDeployables(ctx, packageId, deactivated); err != nil {
		return nil, err
	}
	if rowBool(pkg, "autoDeploy") {
		if err := deps.Store.disarmAutoDeployAfterRetire(ctx, packageId); err != nil {
			return nil, err
		}
	}

	// A PARKED RUN DOES NOT SURVIVE ITS SOURCE (memql#5293). A run at
	// awaiting_confirm is a question waiting for a person's answer, and
	// archiving the source IS the answer -- left open, the list went on
	// saying "a deploy is waiting for you" on a source nobody could deploy.
	// It closes `cancelled` through the same path a person's own stop takes:
	// nothing was built and nothing was published, and `failed` or
	// `abandoned` would tell somebody the cluster lost a run they archived on
	// purpose. Only the PARKED rows: a running run is closed by the node
	// running it and by nothing else, exactly as cancel leaves it.
	//
	// Before the package flips, for the reason everything above is: a close
	// the guard refuses leaves a source that is still active and still says
	// what happened.
	parked, err := deps.Store.parkedDeploymentsForPackage(ctx, packageId)
	if err != nil {
		return nil, err
	}
	for _, run := range parked {
		if cerr := deps.Store.closeDeployment(ctx, deploymentClose{
			DeploymentId: rowString(run, "id"),
			Status:       StatusCancelled,
			Deployables:  nil,
			Error: &Problem{
				Code:    CodeDeploymentCancelled,
				Message: "This deploy was waiting for you when its source was archived. Nothing was built and nothing was published.",
				Fatal:   true,
			},
			FinishedAt: deps.now(),
		}); cerr != nil {
			return nil, cerr
		}
	}

	if err := deps.Store.setPackageStatus(ctx, packageId, "archived"); err != nil {
		return nil, err
	}
	if released == nil {
		released = []string{}
	}
	return resultNode(map[string]any{
		"packageId":           packageId,
		"name":                name,
		"status":              "archived",
		"releasedSites":       released,
		"deactivated":         deactivated,
		"parkedRunsCancelled": len(parked),
	}), nil
}

// handleDeactivateDeployable turns ONE app of a source off (design D2).
//
// # What deactivating is
//
// A source's app is never archived: it is reproducible from the source, so
// what "turn it off" means is to give its address back and stop offering it.
// That is the delete cascade for its site -- domains to `removing`, the row
// stamped deleted, auto-deploy disarmed when this was the last app -- plus the
// name on the source's off-list, which is what skipping at the gate writes and
// what makes the row read `inactive` rather than `not deployed`.
//
// # Offered from every state, live included
//
// A standalone's delete refuses a live row and names the pause as the next
// step. Here the typed confirmation IS the step: the OS says what goes offline
// before it asks, and the owner decided that a source's app should be one
// decision rather than three.
//
// # The order
//
// Site first, off-list second. The deletion is the act; a failure to record
// the preference must not leave a deployable nobody asked to keep.
func (i *Integration) handleDeactivateDeployable(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageId := strings.TrimSpace(stringArg(args, "packageId"))
	name := strings.TrimSpace(stringArg(args, "deployableName"))
	pkg, err := deps.Store.packageById(ctx, packageId)
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, refuse(CodeSourceUnreadable, "no package %q is readable by this caller", packageId)
	}
	if name == "" || !containsString(declaredNames(pkg), name) {
		return nil, refuse(CodeSourceUnreadable,
			"this source does not declare an app called %q, so there is nothing to deactivate by that name", name)
	}
	if strings.TrimSpace(stringArg(args, "confirmName")) != name {
		return nil, refuse(CodeDeactivateConfirmationMismatch,
			"that is not this app's name. Type %q exactly to deactivate it.", name)
	}

	sites, err := deps.Store.sitesForPackage(ctx, packageId)
	if err != nil {
		return nil, err
	}
	var site map[string]any
	for _, s := range sites {
		if rowString(s, "packageDeployableName") == name {
			site = s
			break
		}
	}

	siteId, hostname := "", ""
	domainsReleased := 0
	autoDeployDisarmed := false
	if site != nil {
		siteId, hostname = rowString(site, "id"), rowString(site, "hostname")
		if rowBool(site, "systemOwned") {
			return nil, refuse(CodeSiteSystemOwned,
				"%q is one of this cluster's own surfaces. It is re-seeded at every boot, so deactivating it would leave nobody a way in until the next restart.",
				hostname)
		}
		if err := requireSiteRowAction(ctx, deps.Store, site, "retire"); err != nil {
			return nil, err
		}
		if domainsReleased, err = deps.Store.releaseDomainsForSite(ctx, siteId); err != nil {
			return nil, err
		}
		last, lerr := i.wasLastServableApp(ctx, deps, packageId, siteId)
		if lerr != nil {
			return nil, lerr
		}
		if derr := deps.Store.deleteSite(ctx, siteId); derr != nil {
			return nil, derr
		}
		if last {
			if aerr := deps.Store.disarmAutoDeployAfterRetire(ctx, packageId); aerr != nil {
				return nil, aerr
			}
			autoDeployDisarmed = true
		}
	}
	if err := deps.Store.disableDeployables(ctx, packageId, []string{name}); err != nil {
		return nil, err
	}
	return resultNode(map[string]any{
		"packageId":          packageId,
		"deployableName":     name,
		"siteId":             siteId,
		"hostname":           hostname,
		"domainsReleased":    domainsReleased,
		"autoDeployDisarmed": autoDeployDisarmed,
	}), nil
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// confirmationMatches decides whether what a person typed confirms a site
// (design D9): the site's NAME -- its label under the cluster's domain -- or
// the whole hostname. Typing `storefront.memql.example.com` for every archive
// and delete was the owner's complaint; the label is what a person calls the
// thing, and the site id the call already carries is what makes the label
// unambiguous.
//
// A bare apex has no label apart from itself: `example` does not confirm
// `example.com`.
func confirmationMatches(typed, hostname string) bool {
	typed = strings.ToLower(strings.TrimSpace(typed))
	host := strings.ToLower(strings.TrimSpace(hostname))
	if typed == "" || host == "" {
		return false
	}
	if typed == host {
		return true
	}
	label, rest, found := strings.Cut(host, ".")
	if !found || !strings.Contains(rest, ".") {
		return false
	}
	return typed == label
}

// confirmationWord is the name a refusal tells a person to type: the label
// when the hostname has one, else the hostname itself.
func confirmationWord(hostname string) string {
	host := strings.ToLower(strings.TrimSpace(hostname))
	label, rest, found := strings.Cut(host, ".")
	if !found || !strings.Contains(rest, ".") {
		return host
	}
	return label
}

// handleSetAutoDeploy flips the switch. Under the CALLER's actor, unstamped:
// the mutation is owned and the write guard is the authorization.
func (i *Integration) handleSetAutoDeploy(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageId := strings.TrimSpace(stringArg(args, "packageId"))
	if packageId == "" {
		return nil, refuse(CodeSourceUnreadable, "packageId is required")
	}
	// Builtin args carry bare IDs. Read under the caller and use the stored
	// canonical ID for the nested mutation's write target.
	pkg, err := deps.Store.packageById(ctx, packageId)
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, refuse(CodeSourceUnreadable, "no readable source %q", packageId)
	}
	packageId = rowString(pkg, "id")
	on := boolArg(args, "autoDeploy")
	if err := deps.Store.setAutoDeploy(ctx, packageId, on); err != nil {
		return nil, err
	}
	return resultNode(map[string]any{"packageId": packageId, "autoDeploy": on}), nil
}

func (i *Integration) handleRestorePackage(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	packageId := strings.TrimSpace(stringArg(args, "packageId"))
	if err := deps.Store.setPackageStatus(ctx, packageId, "active"); err != nil {
		return nil, err
	}
	return resultNode(map[string]any{"packageId": packageId, "status": "active"}), nil
}

// ---------------------------------------------------------------------------
// Wiring
// ---------------------------------------------------------------------------

// resolve builds the production Deps LAZILY, once, on first use rather than at
// construction -- the same reasoning component/sitepublish records: the plug-in
// factory runs on every node type and receives only PluginContext, so resolving
// object storage eagerly would build an Azure client on nodes that never
// deploy, or fail the factory on a cluster that hosts no packages at all.
func (i *Integration) resolve() (*Deps, error) {
	i.depsOnce.Do(func() {
		if i.engine == nil {
			i.depsErr = fmt.Errorf("packages: no engine")
			return
		}
		// ONE GitHub App client per node, shared by the store (which renews
		// user tokens), the fetcher and the poll (which mint installation
		// tokens) and the probe (which reads branches and the manifest). One
		// client is one installation-token cache; a second would double the
		// mints against the same rate limit and make "was this cached" a
		// question with two answers. Built even when the cluster has no app
		// configured -- every call then answers github_app_not_configured,
		// which is the cluster's fact rather than a nil to remember.
		//
		// WITH A SOURCE when app/ wired one, so an app registered from the
		// product is seen by the next fetch rather than by the next restart.
		gh := githubapp.FromEnv()
		if i.githubApp != nil {
			gh = githubapp.New(githubapp.Config{}, githubapp.WithConfigSource(i.githubApp))
		}
		s := &store{engine: i.engine, logger: i.logger, github: gh, directDB: i.githubGrantDB}
		i.deps = &Deps{
			Store:           s,
			Fetcher:         newProductionFetcher(s, i.logger, gh),
			Assets:          newProductionAssetImporter(s, gh),
			Builder:         NewWorkbenchBuilder(i.workbench, i.logger),
			FleetBuilder:    i.fleet,
			Stager:          newBlobStager(),
			Roller:          newDeployControlRoller(i.logger),
			Publisher:       newEnginePublisher(i.engine, s, i.logger),
			Auditor:         &engineAuditor{engine: i.engine, logger: i.logger},
			Credentials:     s.resolveCredential,
			Roles:           s.resolveRole,
			Stores:          s.resolveStore,
			PeekCredentials: s.peekCredential,
			GitHubApp:       gh,
			Logger:          i.logger,
			Limits:          DefaultLimits(),
		}
	})
	return i.deps, i.depsErr
}

func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return v
}

func boolArg(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

// placementTargetTypes refuses a placement whose `target` is present and not a
// string. JSON null passes: it is the platform's unset value, the same as an
// absent key, and reads as the serving version like one.
func placementTargetTypes(args map[string]any, key string) error {
	raw, _ := args[key].(map[string]any)
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fields, ok := raw[name].(map[string]any)
		if !ok {
			continue
		}
		target, present := fields["target"]
		if !present || target == nil {
			continue
		}
		if _, isString := target.(string); !isString {
			return fmt.Errorf("placements[%q].target is a %T; it is the string %q or %q, and a target of any other type is refused rather than read as the serving version",
				name, target, edge.TargetServing, edge.TargetCandidate)
		}
	}
	return nil
}

// placementsArg reads the D8 wire shape: an object of deployable name to
// {hostname, accountId, ownDomain, skip}, every key optional, values trimmed.
//
// `skip` is read as either a real bool or the string "true" (boolArg), and the
// tolerance earns its keep: the OS sends a JSON boolean, and for a while it
// sent nothing at all -- its wire builder typed each entry as a string map, so
// the flag had nowhere to go and every "leave this one out" arrived as an
// ordinary placement. The app was then built, published and left at `draft`,
// which is what the person saw. Nothing was wrong on this side, which is
// exactly why finding it took a look at the wire. An
// entry that is not an object is dropped rather than read as an empty
// placement -- the publish stage then refuses the deployable by name for its
// missing hostname, which is a better answer than a silent empty.
func placementsArg(args map[string]any, key string) map[string]Placement {
	out := map[string]Placement{}
	if args == nil {
		return out
	}
	raw, _ := args[key].(map[string]any)
	for name, v := range raw {
		fields, ok := v.(map[string]any)
		if !ok {
			continue
		}
		out[name] = Placement{
			Hostname:  strings.TrimSpace(stringArg(fields, "hostname")),
			AccountId: strings.TrimSpace(stringArg(fields, "accountId")),
			OwnDomain: strings.TrimSpace(stringArg(fields, "ownDomain")),
			Domains:   placementDomains(fields),
			Skip:      boolArg(fields, "skip"),
			// Carried as written and read by the pipeline (placementTargets),
			// which refuses an unknown value before a run opens.
			Target: edge.Target(strings.TrimSpace(stringArg(fields, "target"))),
		}
	}
	return out
}
