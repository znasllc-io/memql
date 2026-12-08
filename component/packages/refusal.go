// Package packages is the offline analysis that decides whether a tree is a
// deployable MemQL package, and what deploying it would do.
//
// Nothing becomes a package by claiming to be one (design D1). Every deploy
// runs this analysis FIRST, offline, with no cluster and no side effects, and
// either produces a report a person can read at the confirm gate or refuses
// with a stable machine-readable code they can act on. The pipeline
// (integrations/packages) calls it; the OS renders what it returns.
//
// The offline half is the point. "This DSL would refuse boot" is an analysis
// refusal here (D12), never a crashlooping node discovered three stages later
// -- so the gates this package runs are literally the gates strict boot runs,
// reached through the memqllint machinery rather than reimplemented.
package packages

import "fmt"

// The refusal catalogue (design section E), stable and machine-readable in the
// sitePublishFromArtifact tradition.
//
// STABILITY IS THE CONTRACT. These strings cross three boundaries -- they land
// on packageDeployment.report, ride the wire to the OS, and are keyed there to
// decide which sentence renders in-surface. Renaming one silently turns a
// known refusal into an unknown one, which the OS renders as the raw server
// message rather than its own copy; that is the designed fallback for a fault
// nobody anticipated, not a place to land a rename.
//
// This package owns the whole catalogue, INCLUDING the code it does not
// itself raise (dsl_requires_authoring). The pipeline raises that one, and
// it is declared here because a catalogue split across packages is a catalogue
// that grows a fourth ad-hoc string the first time somebody cannot find it.
const (
	// -- manifest (section B) --

	// CodeManifestMissing: no memql-package.yaml at the tree root.
	CodeManifestMissing = "package_manifest_missing"
	// CodeManifestInvalid: unparseable, an unknown key, a missing name, a
	// formatVersion this engine does not know, or a deployable name that is
	// empty or repeated. An unknown version REFUSES rather than best-effort
	// parsing: a format that grew a field whose absence changes behaviour
	// would otherwise deploy something the author did not describe. An
	// unknown KEY refuses for the same reason one step down -- `deployabels:`
	// parses fine and describes a package with nothing in it, which would
	// deploy successfully and do nothing.
	//
	// The name rules live under this code rather than under codes of their
	// own because they are manifest VALIDITY, and section E's catalogue is
	// closed: a rule that arrives without a code in the design gets the
	// nearest catalogued one, never a new string invented at the call site.
	CodeManifestInvalid = "package_manifest_invalid"

	// -- declared deployables (section B) --

	// CodeDeployablePathMissing: a declared path does not exist, or is not a
	// directory, inside the tree.
	CodeDeployablePathMissing = "deployable_path_missing"
	// CodeDeployableKindUnknown: kind is not one of the three live values.
	CodeDeployableKindUnknown = "deployable_kind_unknown"
	// CodeDeployableBindingMissing: a shopify_storefront without its binding.
	//
	// THE MANIFEST'S problem, and only that. This code used to be raised from
	// the publish stage as well, for an app with no hostname -- two conditions
	// with different repairs under one name, so the OS could neither name the
	// failure nor send a person to the right stop. It said "A storefront has no
	// store to talk to" for an app that simply had no address yet.
	CodeDeployableBindingMissing = "deployable_binding_missing"
	// CodeDeployableStoreUnknown: the manifest names a store this cluster has
	// no row for, one this caller may not read, or one they may read and not
	// attach (epic memql#5530; Connect Shopify, D3 and D5).
	//
	// DELIBERATELY ONE CODE FOR ALL THREE. Telling a caller which it was would
	// answer "does a store with this domain exist on this cluster" for
	// somebody who may not read stores, and that is the question the store
	// tier exists to refuse. The repair is the same sentence either way:
	// connect a store on the deployable's Store panel.
	//
	// A NOTE, NEVER FATAL (D5). An unbound storefront is placed as a draft
	// with no store, which may go live for design review; a bound one keeps
	// the store it has. Commerce requires a connection.
	//
	// IT IS RAISED AT PUBLISH, NOT AT ANALYSIS, and that is the split this
	// code records: whether a manifest names a store is a manifest fact
	// (CodeDeployableBindingMissing, decided offline), and whether THIS
	// cluster has that store is a cluster read, which Analyze does not make.
	CodeDeployableStoreUnknown = "deployable_store_unknown"
	// CodeDeployableHostnameUnchosen: an app the manifest declares that has
	// never been deployed and was given no hostname in this run's placements.
	//
	// A PLACEMENT problem rather than a manifest one, which is why it is its
	// own code: the repair is to choose an address (or to skip the app), and
	// the surface that does that is Where-it-lives. Split out of
	// CodeDeployableBindingMissing, whose repair is editing the tree.
	CodeDeployableHostnameUnchosen = "deployable_hostname_unchosen"
	// -- discovered DSL (section B) --

	// CodeDslDomainReserved: a discovered dsl/<domain>/ collides with a core
	// engine namespace. The engine's own mount SKIPS such a directory
	// silently (dsl.MountOverlayDomains) -- correct at boot, where the
	// embedded tree must win, and wrong here, where the author believes they
	// shipped that domain. Analysis refuses instead.
	CodeDslDomainReserved = "dsl_domain_reserved"
	// CodeDslAutomationNameTaken: a discovered domain declares an automation
	// under a name another domain of the cluster already declares. Automations
	// are found by their bare name across the whole cluster -- the scheduler, a
	// call by name, a sub-automation step, a resume -- so a name belongs to one
	// automation. When the other is the engine's own, boot keeps the engine's
	// and leaves the package's out; when it is another installed domain's, the
	// two would contend for the name. Either way the package's would not be the
	// automation its name reaches, so analysis refuses it, scoped to the file
	// that declares it. Boot refuses nothing for it, which is why it is not
	// CodeDslRefusesBoot.
	CodeDslAutomationNameTaken = "dsl_automation_name_taken"
	// CodeDslConstructNameTaken: a discovered domain declares a construct of
	// another kind -- a query, a builtin, a concept, a shape, a prompt, ... --
	// under a bare name the engine's own tree or a compiled pack declares for
	// a construct found in the same registry, or one another installed domain
	// declares. A construct is reached by its bare name wherever no namespace
	// is written, so a name the engine uses is the engine's: a node leaves
	// such a domain out, and analysis refuses it, scoped to the file.
	CodeDslConstructNameTaken = "dsl_construct_name_taken"
	// CodeDslExecutorTaken: a discovered domain declares a builtin binding an
	// executor a builtin of the engine's own tree or of a compiled pack binds.
	// A gate belongs to the construct, not to the executor, so the executor
	// is reached only through the construct that owns it; the package calls
	// that construct instead. A node leaves such a domain out.
	CodeDslExecutorTaken = "dsl_executor_taken"
	// CodeDslDomainNameInvalid: a discovered dsl/<domain>/ directory is named
	// something that is not exactly a domain name -- surrounding space, upper
	// case, a character a domain name does not take, or a near-copy of an
	// engine or pack domain's name. Nothing is mounted under such a name.
	CodeDslDomainNameInvalid = "dsl_domain_name_invalid"
	// CodeDslRefusesBoot: the package's DSL does not survive the Init-grade
	// gates strict boot runs. Carries the construct-level errors boot would
	// print.
	CodeDslRefusesBoot = "dsl_refuses_boot"
	// CodeDslAccessGateForeignDeployable (design record 2026-10-29, D5): a
	// construct is gated with @accessGate naming a deployable this package's
	// manifest does not declare. A site opens a gate only for the deployable
	// name its own package gave it, so the construct could only ever answer 404
	// -- and a name that happens to match another product's deployable would be
	// a gate cut into somebody else's app. Scoped to the construct's file, and
	// fatal.
	CodeDslAccessGateForeignDeployable = "dsl_access_gate_foreign_deployable"
	// CodeDslAccessGateForeignDomain: the same rule's other half. A gated
	// construct belongs to a package through the DSL domain of the concept it
	// reads or writes, and a site opens it only when its package ships that
	// domain (package.dslDomains). This one is bound to a concept of a domain
	// the package does not ship -- an engine concept, or another package's -- so
	// it could only ever answer 404. Scoped to the construct's file, and fatal.
	//
	// ITS OWN CODE rather than the deployable's, because the repair is a
	// different line: there it is the deployable= an author typed, here it is
	// which concept the construct is bound to.
	CodeDslAccessGateForeignDomain = "dsl_access_gate_foreign_domain"

	// -- source form (D1) --

	// CodeSourceTooLarge: the snapshot exceeds the publisher-grade limits.
	CodeSourceTooLarge = "source_too_large"
	// CodeBundlePathInvalid: a zip entry escaping the tree root, absolute, or
	// otherwise not a valid path. Shares its spelling with
	// sitePublishFromArtifact's code for the same condition on purpose: it is
	// the same refusal about the same kind of archive, and one vocabulary
	// across both is what lets the OS render one sentence.
	CodeBundlePathInvalid = "bundle_path_invalid"
	// CodeSourceUnreadable: the fetched snapshot is not an archive this
	// engine can open at all. Spelled in the source_* family beside
	// source_too_large because it is about the SOURCE snapshot rather than a
	// site bundle -- sitePublishFromArtifact's bundle_unreadable is the same
	// condition one layer down, on a different object.
	CodeSourceUnreadable = "source_unreadable"

	// -- personal source credentials (epic memql#4885, D10) --
	//
	// The three below are raised where a package's credentialId is RESOLVED
	// -- the fetcher, the poll, and the sourceCredentialCreate capability --
	// and none is a flavour of source_unreadable, because each names a
	// repair that lives somewhere else: on the Source stop (switch the
	// credential), in Settings (add one), or in the choice of source form.

	// CodeCredentialNotFound: the package names a credential its OWNER
	// cannot read. Resolution runs under the package owner's actor through
	// an owner-scoped query, so "does not exist" and "belongs to somebody
	// else" are the SAME zero rows -- and the sentence must not claim to
	// know which. A package naming another person's credential is refused
	// by name, before any request leaves the cluster.
	CodeCredentialNotFound = "credential_not_found"
	// CodeCredentialRevoked: the credential resolves and is `revoked`. The
	// row stays as history; every source fetching under it refuses here
	// until it is switched to another credential.
	CodeCredentialRevoked = "credential_revoked"
	// CodeSourceHostUnsupported: a credential (or a source) names a host this
	// cluster does not fetch from. github.com is the only host today, and
	// the alternative is the other source form -- a zip of the same tree.
	// Raised by normalizeCredentialHost and parseGitHubRepo alike, and
	// answered by the probe as a typed REASON rather than thrown, so the
	// Source stop renders one repair for the condition however it was
	// reached.
	CodeSourceHostUnsupported = "source_host_unsupported"

	// -- GitHub App grants (epic memql#4912, C1/C6/D) --
	//
	// Five codes for a credential that is not a pasted token but an
	// authorization GRANT, and each exists because the token vocabulary
	// above answers the wrong question under one. The rule they share:
	// a grant's failure names a repair the PERSON can carry out, and
	// never a fact about the repository, because under a grant this
	// cluster genuinely does know the difference.

	// CodeReconnectRequired: GitHub refused the grant itself -- the user
	// token expired and the refresh token is spent or revoked, or the
	// person revoked the authorization at GitHub. It must NEVER be read
	// as credential_cannot_see_it or as "private, or not there": under a
	// token those three are one 404 and the cluster cannot tell them
	// apart, but under a grant a 401 on the authorization endpoint is a
	// different fact with a different repair -- reconnect, which is one
	// click and no typing.
	CodeReconnectRequired = "reconnect_required"
	// CodeRepositoryNotInstalled: the grant is good, the person can see
	// the repository, and the App is not installed ON it. The repair is
	// an installation link rather than another credential, and answering
	// it as a 404 would send somebody hunting for a permission problem
	// that does not exist.
	CodeRepositoryNotInstalled = "repository_not_installed"
	// CodeInstallationPending: an installation is waiting for an
	// organization owner's approval. Named BY ORGANISATION, because the
	// repair belongs to somebody else and the person's only useful next
	// step is knowing whom to ask. Distinct from
	// repository_not_installed: there the person can act, here they
	// cannot.
	CodeInstallationPending = "installation_pending"
	// CodeGithubAppNotConfigured: this cluster has no GitHub App -- the
	// six MEMQL_GITHUB_APP_* values are absent -- so Connect is not
	// offered at all and the pasted token is the whole Source stop. An
	// operator's condition, not a person's, and the sentence says so
	// rather than implying somebody typed something wrong.
	CodeGithubAppNotConfigured = "github_app_not_configured"

	// -- raised on the identity node, catalogued here --
	//
	// The connect callback runs in component/identity and its refusal
	// reaches a person through the same OS copy table every code above
	// does, so it is catalogued here for the same reason
	// dsl_requires_authoring is: a catalogue split across packages
	// grows a fourth ad-hoc string.

	// CodeConnectStateInvalid: the connect state was expired, replayed,
	// or never issued. Consumed exactly once under a compare-and-swap,
	// so the SECOND click on a link is this code and not a second grant.
	CodeConnectStateInvalid = "connect_state_invalid"

	// The five below are raised while a cluster owner registers the cluster's
	// GitHub App from the product (design record
	// 2026-09-20-github-app-setup): by githubAppSetupBegin and githubAppRemove
	// over the stream, and by the two identity routes the round trip to GitHub
	// passes through. Catalogued here with connect_state_invalid, and for its
	// reason.

	// CodeGithubAppManagedByEnvironment: the deployment set
	// MEMQL_GITHUB_APP_*, so the app is the operator's. The environment
	// outranks stored rows everywhere they are read, so a registration made
	// from the product would be written and then ignored -- refused instead,
	// naming who does own it.
	CodeGithubAppManagedByEnvironment = "github_app_managed_by_environment"
	// CodeGithubAppSetupForbidden: the caller is not a cluster owner, or
	// stopped being one between beginning a registration and GitHub sending
	// them back. The app is the deployment's -- every person's grant is made
	// against it -- so registering or removing one is an owner's act.
	CodeGithubAppSetupForbidden = "github_app_setup_forbidden"
	// CodeGithubAppSetupInvalid: the organization named is not something
	// GitHub would accept as an account login. Refused before anything is
	// written, because it becomes a path segment of the URL a form posts to.
	CodeGithubAppSetupInvalid = "github_app_setup_invalid"
	// CodeGithubAppSetupStateInvalid: the setup state was expired, replayed,
	// never issued, or belongs to the Connect flow. connect_state_invalid's
	// sibling, kept separate because the repair is different: start setting
	// GitHub up again, rather than pressing Connect again.
	CodeGithubAppSetupStateInvalid = "github_app_setup_state_invalid"
	// CodeGithubAppSetupFailed: GitHub sent the owner back and the app could
	// not be kept -- the one-time code was refused, the app came back asking
	// for more than this cluster's manifest did, the cluster could not name
	// its own domain, or the six values could not be stored. Nothing is
	// half-registered: the stored values are all six or none.
	CodeGithubAppSetupFailed = "github_app_setup_failed"

	// The five below end Connect Shopify (design record
	// 2026-09-23-connect-shopify, 12.6): answered by its callback on the
	// identity node, GET /auth/shopify/callback, beside connect_state_invalid,
	// which it answers too.

	// CodeExchangeFailed: the provider did not trade the approval for a token
	// -- it refused the code, could not be reached, or answered without one.
	// Nothing was written, and the repair is to connect again. GitHub Connect
	// answers it too, for the same fault.
	CodeExchangeFailed = "exchange_failed"
	// CodeSignatureInvalid: the callback did not carry Shopify's signature
	// for the shop Connect was begun for -- the HMAC failed under the app's
	// client secret, or `shop` named another store. Checked BEFORE the state
	// is spent, so nothing was: the Connect the person began can still finish.
	// Usually the saved client secret is not the app's.
	CodeSignatureInvalid = "signature_invalid"
	// CodePermissionLost: the person who began no longer may finish. Judged at
	// the callback under their role then, not when they pressed Connect: their
	// account is gone or inactive, or they no longer hold the store part, read
	// the store, or write the storefront.
	CodePermissionLost = "permission_lost"
	// CodeScopesMissing: the approval granted less than the storefront needs
	// -- a Storefront API scope is missing, so its catalog or cart would fail.
	// The app's required scopes are what to fix, in Shopify. A missing Admin
	// read scope is shown, never refused.
	CodeScopesMissing = "scopes_missing"
	// CodeStorefrontTokenFailed: the store IS connected and the Storefront
	// token could not be minted (Shopify allows 100 per app). Pressing Connect
	// again retries only the mint; pasting a token is the other repair.
	CodeStorefrontTokenFailed = "storefront_token_failed"

	// The eleven below are answered by Connect Shopify's four builtins
	// (integrations/shopify/connect.go: shopifyConnectStatus,
	// shopifyStoreAppSave, shopifyConnectBegin, shopifyStorefrontTokenSet)
	// over the stream, as githubConnectBegin answers its reasons. Catalogued
	// here with the callback's, for connect_state_invalid's reason.

	// CodeSiteNotWritable: the storefront named is not one the caller may
	// write -- or not one they can read at all -- so Connect acts on nothing.
	// The store is resolved from the site on the server, never from the
	// browser, and this is the first question that resolution asks.
	CodeSiteNotWritable = "site_not_writable"
	// CodeNotAStorefront: the site is not a shopify_storefront, so it has no
	// store to connect.
	CodeNotAStorefront = "not_a_storefront"
	// CodeStoreNotNamed: no run that published this storefront named a store
	// (its deployable's binding.store), or the name is not a myshopify.com
	// domain. Deploying the storefront with its manifest naming the store is
	// the repair.
	CodeStoreNotNamed = "store_not_named"
	// CodeStoreRedacted: the store's data was purged on Shopify's shop/redact,
	// and a purged store is not connected again.
	CodeStoreRedacted = "store_redacted"
	// CodeAppCredentialsInvalid: a Save was missing the app's client ID or its
	// client secret, or carried one far too long to be Shopify's.
	CodeAppCredentialsInvalid = "app_credentials_invalid"
	// CodeSecretNameAmbiguous: more than one row carries the name a credential
	// is kept under, and the resolver reads the first, so no write could say
	// which one it changed. Nothing was written; a cluster owner removes the
	// duplicate.
	CodeSecretNameAmbiguous = "secret_name_ambiguous"
	// CodeStoreNotConnected: a Storefront token needs a store row to point
	// from, and this store has none yet. Connect first.
	CodeStoreNotConnected = "store_not_connected"
	// CodeStorefrontTokenRequired: an empty token clears the store's, and a
	// live storefront is bound to it and would stop serving its catalog.
	CodeStorefrontTokenRequired = "storefront_token_required"
	// CodeStorefrontTokenInvalid: the pasted token did not answer the store's
	// Storefront API. Nothing was kept.
	CodeStorefrontTokenInvalid = "storefront_token_invalid"
	// CodeShopifyAppNotSaved: there is no app to connect with -- nothing is
	// pending, and the store has no current app with its webhook secret. The
	// app's client ID and secret are saved on the Store panel first (D7).
	CodeShopifyAppNotSaved = "shopify_app_not_saved"

	// -- reported, not fatal (D3, and the target model's D9) --

	// CodeGoPackNotDeployable: a bff/ with a go.mod. Reported per-half and
	// NON-fatal: the rest of the package deploys, and the report says where
	// Go delivery actually happens today. Full Go delivery is its own epic.
	CodeGoPackNotDeployable = "go_pack_not_deployable"
	// CodeDeployableTargetNotOffered (epic memql#4885, D9): a declared kind
	// the target model KNOWS and does not OFFER -- ios, android, macos
	// (KnownUnofferedKinds). Scoped to the app, fatal to that app and NOT to
	// the package, reported exactly as go_pack_not_deployable is: the build
	// and publish stages skip the app and the rest deploys. Distinct from
	// deployable_kind_unknown, which stays fatal, because the two say
	// opposite things to an author -- "not yet" versus "not a thing".
	CodeDeployableTargetNotOffered = "deployable_target_not_offered"
	// CodeDslLanguageLineUnread (epic memql#5356): a memql.toml at the root of
	// the package's dsl/ directory. No mount reads a root file -- each domain
	// declares its language line in its own dsl/<domain>/memql.toml -- so boot
	// ignores it and the package deploys. Reported so the author learns the
	// file governs nothing; never fatal, and never under dsl_refuses_boot,
	// because it refuses nothing at boot.
	CodeDslLanguageLineUnread = "dsl_language_line_unread"

	// -- recorded on an outcome, not fatal (epic memql#4885, D8) --
	//
	// The two optional halves of a first-deploy placement run under the
	// caller's actor as the same calls the page makes, and when the guard
	// behind one refuses, the refusal lands on that deployable's OUTCOME
	// (DeployableOutcome.AccountRefusal / DomainRefusal) with the server's
	// own sentence, and the publish goes on: the site is live at its cluster
	// address either way. Codes rather than bare sentences so the
	// Where-it-lives stop can key a headline; the sentence is the guard's.

	// CodeDeployableAccountRefused: updateSiteAccount was refused for the
	// site the deploy just created.
	CodeDeployableAccountRefused = "deployable_account_refused"
	// CodeDeployableDomainRefused: customDomainAdd was refused -- a hostname
	// under the cluster's own domain, a collision, or the per-site cap.
	CodeDeployableDomainRefused = "deployable_domain_refused"

	// -- the build surface (epic memql#4900, task memql#4901) --
	//
	// Four codes rather than one, because they send a reader to four
	// different places. A FAILED build is the author's build script; a
	// TIMEOUT is the author's build script taking too long, which is a
	// different repair and a different sentence; no_workbench_peer is an
	// operator fact about this cluster that the author can do nothing about;
	// and no_worker_available is the same shape one layer over, about the
	// person's own machines.

	// CodeDeployableBuildFailed: the build command exited non-zero, or the
	// surface could not read its output back. Carries the log tail. Spelled
	// as a constant now that four codes share the family; the string is
	// unchanged, because it already crossed the wire to the OS.
	CodeDeployableBuildFailed = "deployable_build_failed"
	// CodeDeployableBuildTimeout: the command outlived its timeout and was
	// stopped, process group and all. Distinct from a failure because the
	// repair is: make the build faster, or raise
	// MEMQL_PACKAGES_BUILD_TIMEOUT_SECONDS.
	CodeDeployableBuildTimeout = "deployable_build_timeout"
	// CodeNoWorkbenchPeer: this node is configured to build on a workbench
	// node and cannot reach one. NOT a flavour of build_failed: nothing was
	// built, nothing was wrong with the package, and the fix is a cluster's
	// rather than a person's.
	CodeNoWorkbenchPeer = "no_workbench_peer"
	// CodeNoWorkerAvailable: a deployable whose target builds on the owner's
	// own Fleet, with no machine that matches. The sentence names every
	// machine considered and why each was ruled out (task memql#4904).
	CodeNoWorkerAvailable = "no_worker_available"

	// CodeDeploymentAbandoned: the sweep closed a run whose heartbeat stopped
	// (epic memql#4900, task memql#4902). Catalogued beside the
	// build codes because a person meets it in the same place, and stated as
	// its own because it is the one refusal in this catalogue that is about
	// the CLUSTER rather than about the package: nothing was wrong with the
	// source, and the repair is Retry. What the run had already changed depends
	// on the stage it reached, and its sentence says (abandonedMessage).
	CodeDeploymentAbandoned = "deployment_abandoned"

	// CodeDeployableSkipped: an app a person chose to leave out of this run
	// (memql#4930). Recorded on the row rather than omitted, because
	// `deployables` promises one entry per manifest deployable and a missing
	// entry reads as "nothing happened". NOT fatal and NOT a failure: a
	// partial deploy is a complete run, and rollback and update detection
	// read it as "not this run" rather than as removed.
	CodeDeployableSkipped = "deployable_skipped"

	// The delete and cancel refusals (epic memql#4937).

	// CodeSiteNotDeletable: a delete asked of a deployable that is still
	// serving, or could. Delete is the fourth rung of the D10 lifecycle and
	// only ever runs from `archived` or `draft` -- the two states nothing is
	// served from. Its sentence names the next step, because "pause it first"
	// is the whole answer.
	CodeSiteNotDeletable = "site_not_deletable"

	// CodeDeleteConfirmationMismatch: the typed name did not match the site's.
	// The label under the cluster's domain or the whole hostname both confirm
	// (confirmationMatches); anything else is this. Verified SERVER-side for
	// the reason siteArchive's is -- a confirmation a client could skip is not
	// one.
	CodeDeleteConfirmationMismatch = "delete_confirmation_mismatch"

	// CodeDeactivateConfirmationMismatch: the typed name did not match the
	// app's manifest name. Deactivating a source's app asks for the APP'S
	// name rather than its hostname -- the hostname is generated and is not
	// what a person calls the thing -- and it is verified here for the same
	// reason the two above are.
	CodeDeactivateConfirmationMismatch = "deactivate_confirmation_mismatch"

	// CodeSiteSystemOwned: a lifecycle write asked of one of the cluster's own
	// surfaces. The write guard beside executeWrite refuses these whoever
	// asks; this refuses earlier so the sentence names the reason rather than
	// the guard.
	CodeSiteSystemOwned = "site_system_owned"

	// CodeDeploymentNotCancellable: a cancel asked of a run with nothing left
	// to stop -- already terminal, or at or past `staging_dsl`. From the roll
	// on there is no cancel, because a roll restarts the cluster onto staged
	// MemQL and stopping half way through is the one outcome worse than either
	// finishing or not starting.
	CodeDeploymentNotCancellable = "deployment_not_cancellable"

	// CodeDeploymentCancelled: the run a person stopped. Its own code and its
	// own terminal status, NOT a flavour of failed -- the same distinction
	// CodeDeploymentAbandoned draws, and for a sharper reason: this one names
	// a choice somebody made, and reporting it as a fault would tell them
	// their own click broke something.
	CodeDeploymentCancelled = "deployment_cancelled"

	// CodeSnapshotUnavailable: a retry named an earlier run whose stored
	// snapshot this cluster cannot read -- most often a run from before
	// snapshots were kept. The repair is an ordinary deploy, which fetches
	// the source again, and the sentence says so.
	CodeSnapshotUnavailable = "snapshot_unavailable"

	// -- raised outside this package, catalogued here --

	// CodeDslRequiresAuthoring (D9): raised by the pipeline at deploy start,
	// before any build or stage, and by Rollback for the same reason.
	//
	// It was dsl_requires_cluster_owner until developers were admitted. The
	// code is renamed rather than kept for compatibility because this repo is
	// pre-release and carries no shims: a code whose name says cluster owner,
	// answering a gate that admits developers, is a message that tells the
	// caller most likely to see it exactly the wrong thing.
	CodeDslRequiresAuthoring = "dsl_requires_authoring"

	// -- Pipelines (epic memql#5477; substrate codes, epic memql#5478) --
	//
	// Raised by component/pipelines, component/pipelinerun and the
	// substrate's runner, and catalogued here for dsl_requires_authoring's
	// reason: MemQL OS reads its copy table's coverage from THIS file. Each is
	// a LITERAL rather than a reference to pipelines' constant because that
	// reading is text -- the OS test's pattern matches `CodeX = "..."` and
	// nothing else -- and refusal_pipelines_parity_test.go holds the two
	// spellings together in both directions. What each code means, and its
	// class (a refusal, a failure, a skip or a note), is declared once, in
	// component/pipelines/refusal.go.
	//
	// A pipeline's codes land on the PIPELINE RUN and its check run, never on
	// a deploy: a manifest whose pipeline: block cannot compile is a failed
	// run with one of these (D9), and the source it sits in still deploys.

	// The manifest's block and the plan compiled from it.
	CodePipelineNotDeclared       = "pipeline_not_declared"
	CodePipelineStageInvalid      = "pipeline_stage_invalid"
	CodePipelineStepInvalid       = "pipeline_step_invalid"
	CodePipelineSelectInvalid     = "pipeline_select_invalid"
	CodePipelineSelectMissing     = "pipeline_select_missing"
	CodePipelineEventUnknown      = "pipeline_event_unknown"
	CodePipelineBucketUnknown     = "pipeline_bucket_unknown"
	CodePipelineServiceUnknown    = "pipeline_service_unknown"
	CodePipelineNeedUnknown       = "pipeline_need_unknown"
	CodePipelineSecretInvalid     = "pipeline_secret_invalid"
	CodePipelineSecretNotAllowed  = "pipeline_secret_not_allowed"
	CodePipelineFleetNotConsented = "pipeline_fleet_not_consented"

	// The trigger: a fork head is refused, never queued (D6).
	CodePipelineForkRefused = "pipeline_fork_refused"

	// The run.
	CodePipelineRunnerUnavailable      = "pipeline_runner_unavailable"
	CodePipelineExecutorError          = "pipeline_executor_error"
	CodePipelineExecutionUncertain     = "pipeline_execution_uncertain"
	CodePipelineAdmissionClosed        = "pipeline_admission_closed"
	CodePipelineSecretMissing          = "pipeline_secret_missing"
	CodePipelineDisconnected           = "pipeline_disconnected"
	CodePipelineBranchInvalid          = "pipeline_branch_invalid"
	CodePipelineCheckPermissionMissing = "pipeline_check_permission_missing"

	// Skips: a step the plan or the run decided not to execute.
	CodePipelineStageBlocked = "pipeline_stage_blocked"
	CodePipelineNotAffected  = "pipeline_not_affected"

	// The substrate's (epic memql#5478): where a step executes.
	CodePipelineStepTimeout         = "pipeline_step_timeout"
	CodePipelineRunCeiling          = "pipeline_run_ceiling"
	CodePipelineNoMachineForNeed    = "pipeline_no_machine_for_need"
	CodePipelineFleetDisabled       = "pipeline_fleet_disabled"
	CodePipelineJobRejected         = "pipeline_job_rejected"
	CodePipelineJobUnschedulable    = "pipeline_job_unschedulable"
	CodePipelineImagePullFailed     = "pipeline_image_pull_failed"
	CodePipelineCloneFailed         = "pipeline_clone_failed"
	CodePipelineServiceFailed       = "pipeline_service_failed"
	CodePipelineStepCancelled       = "pipeline_step_cancelled"
	CodePipelineNodeLost            = "pipeline_node_lost"
	CodePipelineArtifactTooLarge    = "pipeline_artifact_too_large"
	CodePipelineArtifactMissing     = "pipeline_artifact_missing"
	CodePipelineArtifactUnavailable = "pipeline_artifact_unavailable"
	CodePipelineLogCapped           = "pipeline_log_capped"
	CodePipelineTimingsUnreadable   = "pipeline_timings_unreadable"
	CodePipelineOutcomeTrimmed      = "pipeline_outcome_trimmed"
	CodePipelineIsolationUnenforced = "pipeline_isolation_unenforced"
	CodePipelineStepDiskExceeded    = "pipeline_step_disk_exceeded"
	CodePipelineStepMemoryExceeded  = "pipeline_step_memory_exceeded"
	CodePipelineAlreadyConnected    = "pipeline_already_connected"
)

// Re-running only what failed (epic memql#5479): a step a failed-only re-run
// carries over (a skip), and the refusal of one with nothing to run again.
const (
	CodePipelinePassedEarlier  = "pipeline_passed_earlier"
	CodePipelineNothingToRerun = "pipeline_nothing_to_rerun"
)

// The notify stage (epic memql#5480): a channel it may not deliver to, and a
// delivery that failed or had not arrived when the stage stopped waiting.
// Each fails the notify step, on the pipeline run, never a deploy.
const (
	CodePipelineChannelMissing    = "pipeline_channel_missing"
	CodePipelineChannelArchived   = "pipeline_channel_archived"
	CodePipelineChannelNotAllowed = "pipeline_channel_not_allowed"
	CodePipelineChannelInvalid    = "pipeline_channel_invalid"
	CodePipelineNotifyFailed      = "pipeline_notify_failed"
	CodePipelineNotifyUndelivered = "pipeline_notify_undelivered"
)

// Security reports fail the pipeline when ingestion cannot be established.
const (
	CodePipelineSARIFDeliveryFailed = "pipeline_sarif_delivery_failed"
	CodePipelineSARIFUndelivered    = "pipeline_sarif_undelivered"
)

// Refusal is an analysis or pipeline failure carrying a stable Code.
//
// It is an error so it can travel the ordinary Go path, and it carries the
// code separately so no caller has to parse a message to key on it.
type Refusal struct {
	// Code is one of the catalogue constants above.
	Code string
	// Detail is the sentence a person reads. The OS renders the server's
	// sentence VERBATIM, in-surface, so this text is the product copy for
	// this failure -- write it for the person who typed the repo URL.
	Detail string
	// Scope names the half the refusal is about when the package has halves:
	// a deployable name, a dsl domain, a path. Empty for package-wide.
	Scope string
}

func (r *Refusal) Error() string {
	if r.Scope == "" {
		return fmt.Sprintf("%s: %s", r.Code, r.Detail)
	}
	return fmt.Sprintf("%s (%s): %s", r.Code, r.Scope, r.Detail)
}

// refuse builds a package-wide Refusal.
func refuse(code, format string, a ...any) *Refusal {
	return &Refusal{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// refuseScoped builds a Refusal about one half of the package.
func refuseScoped(code, scope, format string, a ...any) *Refusal {
	return &Refusal{Code: code, Scope: scope, Detail: fmt.Sprintf(format, a...)}
}

// RefusalCode reports the stable code carried by err, or "" when err is not a
// Refusal. Exposed so callers -- and tests -- key on the NAME rather than on
// the prose, which is what makes the prose safe to improve.
func RefusalCode(err error) string {
	if r, ok := err.(*Refusal); ok {
		return r.Code
	}
	return ""
}
