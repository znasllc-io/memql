package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestOnlyAllowlistedPackagesStampInternalOrigin makes component/auth's
// call_origin.go rule enforceable instead of advisory (memql#2889).
//
// The rule it polices: internal origin is the ONE thing that opens the
// @serverOnly gate, and that gate is what stands between the wire and six
// read-only constructs that return directory-grade PII -- primaryEmail, phone,
// birthdate, role, group membership, suspension state -- for any user id or
// email a caller names, plus enumeration of the entire active-user table.
// call_origin.go says "never call it in a request handler on a context derived
// from an inbound request", and until now nothing checked that.
//
// WHY THIS PARSES RATHER THAN GREPS. A grep for the symbol over-reports, and
// not only on comments. Three real examples on this tree:
//
//   - component/auth/call_origin.go -- the doc comment stating the rule;
//   - component/grpc/server.go -- a comment explaining why the wire path has
//     none, which a naive gate would read as the wire path having one;
//   - component/language/annotations/registry.go:92 -- a STRING LITERAL, the
//     user-facing description of the @serverOnly annotation. Stripping
//     comments would not have caught that one.
//
// Every one is prose about the rule. A gate that cannot tell prose from a call
// either fails on its own documentation or needs a file allowlist that defeats
// the point. This also resolves import aliases, because several files import
// component/auth under a name of their own.
//
// WHY AN ALLOWLIST AND NOT A DENYLIST OF WIRE PACKAGES. A denylist protects
// the packages someone thought of. The population that may legitimately stamp
// internal origin is small, stable, and known; anything joining it is a change
// worth a reviewer looking at deliberately. A new package that starts stamping
// fails here by default, which is the direction the failure should point.
//
// WHAT THIS DOES NOT CATCH. Stated precisely, because an over-claimed
// guarantee is worse than a modest one. These limits were enumerated in PR
// #2933, a parallel solution to memql#2889 by session saa954c that did not
// land; they are its work, carried over because they are true of this gate too
// and were the better half of that PR.
//
//   - A new caller INSIDE an already-allowlisted package. Granularity is
//     per-package, and component/memql and app are large. Within those, this
//     is documentation rather than a gate.
//   - Laundering through an exported, context-returning wrapper in an
//     allowlisted package. None exists today -- component/automations'
//     originForSource is unexported -- but exporting one would open a hole
//     this cannot see.
//     (The identity-admin gate was listed here as a third gap: the gate is the
//     only thing making its allowlist entry safe, and nothing asserted it.
//     memql#2934 closed that for the templ console's HTTP routes, and
//     memql#3324 moved the writes to component/identity/adminops and moved the
//     assertion with them -- gate_test.go drives EVERY operation with every
//     role and asserts the engine is not reached below owner/admin, which is a
//     tighter statement than "every route is registered with `gated`" because
//     it is about the code path rather than the registration. memql#3380 then
//     retired the last templ surface, /admin/deployments, once a deploy call
//     could cross the mesh to the identity node; route_gate_test.go stays,
//     now covering the sign-in routes and the /admin/ signpost that remain.)
//
// WHY IT CATCHES MORE THAN THE COMPILER WOULD. go/parser ignores build
// constraints, so this sees files no CI lane compiles. app/integrations_identity.go
// is `//go:build identity` and does stamp internal origin (line 622); per
// memql#2903 the tagged lanes did not `go test` at all, so a violation added to
// a tagged file would have reached main unexamined. That gap is closed --
// #2903 added the utcp and identity lanes plus scripts/citags, a gate that fails
// the build if a tagged suite ever loses its lane again -- but this check is
// still the broader one: it sees files under EVERY tag, including tags no lane
// will ever run (clustere2e, telnyx_live), because go/parser ignores build
// constraints entirely.
func TestOnlyAllowlistedPackagesStampInternalOrigin(t *testing.T) {
	// Directory -> why that package may stamp internal origin.
	//
	// Entries normally perform SERVER-INITIATED work: boot, migration,
	// reconciliation, or a system query on behalf of no caller. The explicit
	// REQUEST-DERIVED exceptions below must have their own tested admission
	// boundary; they do not authorize general request handlers to stamp origin.
	//
	// Of these, all but component/automations apply the stamp INLINE as the
	// argument to a single Execute, so the marked context dies at that call
	// and its blast radius is one query. component/automations is the one that
	// produces a context which propagates into further dispatch -- which is
	// exactly where memql#2879 found a live inheritance hole, and why it now
	// stamps client explicitly on the untrusted branch rather than passing the
	// parent through.
	allowed := map[string]string{
		"app":                         "identity integration wiring at boot; no request in scope",
		"component/auth":              "defines the stamp, and resolves an identity from claims before any actor exists",
		"component/automations":       "trusted automation dispatch; the untrusted branch stamps CLIENT (memql#2879)",
		"component/identity":          "identity store internals, server-initiated; and the audit sink (EngineAuditSink), whose one stamp is on the createAuditEvent it composes, because that cluster-owner-tier create admits only a cluster owner or server code and the sink records every caller's decisions (memql#5624)",
		"component/identity/adminops": "identity-admin write surface -- REQUEST-DERIVED; its precondition (every path is downstream of the owner/admin gate in the same function) is asserted by component/identity/adminops/gate_test.go, memql#3324",
		"component/identity/roletest": "bounded persona provisioning and an organization role persona's membership -- REQUEST-DERIVED; three stamps, each the argument of one call and never handed to a caller. Start's two inline stamps open user creation and, for an existing persona whose name is stale, its rename (rename(): updateUser with a payload of displayName alone, which leaves everything the persona may do as it was), only after fresh operator authentication and the owner/developer role boundary, with a server-generated reserved persona ID and unchanged actor. deployment() stamps internal origin and the role-test system actor on the membership reads and writes -- groupById, groupsForUser and writeGroupMembership -- on Start, End, the sweep of this operator's expired tests, List, and the verification of an organization role's test session. They are the deployment's: a membership is an unowned row written only by @serverOnly mutations, as integrations/groups places every other one, and End from the test's own tab and every verification run on the persona's own request, whose actor could read no membership row. No caller names what they touch: the persona is the reserved server-generated ID, the group the one the installed role's organization derives (organizationGroupID). service_db_test.go exercises denied roles, nested tests, revoked credentials, the rename writing the name alone, the membership's placement, its removal on End and its removal at the operator's next Start or End after a test expires or its End fails to remove it",
		"integrations/installation":   "native installation-selection host -- REQUEST-DERIVED, restricted to the single selection.go admission stamp below. selection_gate_test.go proves every public entry rejects unidentified/anonymous/synthetic/stand-in/insufficient actors before I/O and preserves the resolved actor, credential scopes, delegation ceilings and cancellation. The unexported context feeds captured workflows with closed native operation maps and no general engine dispatch; artifact/revision/source proofs and exact requester remain mandatory (artifacts_workflow_test.go, preparation_promotion_db_test.go, selection_test.go)",
		"component/identity/pat":      "personal-access-token store, server-initiated",
		// The campaigns sending engine and the event-email rule runtime (epic
		// memql#4819). SERVER-INITIATED, not request-derived: the callers are a
		// drain worker on a ticker, an unauthenticated tracking endpoint whose
		// only authorization is a signed token, and an authored automation the
		// scheduler fired -- none of them an HTTP handler acting on a caller's
		// argument.
		//
		// The stamp is not a widening. Every mutation it is for is @serverOnly
		// (memql#4820 D15): the six campaign lifecycle and progress writers, the
		// engagement writer, and the two that record what the engine made of a
		// rule. Origin defaults to CLIENT and the function validator refuses an
		// unstamped @serverOnly write with only a WARN -- so without the stamp
		// the worker's counters silently never land, the tracking pixel records
		// nothing, and a rule's status stays draft with the reason in one
		// replica's log. That is the shape of bug that survives a release, which
		// is why these two packages stamp rather than being exempted from the
		// annotation.
		//
		// One more caller, and the one a person could reach: the provider
		// feedback ingester, which stamps the staged inbound row it worked
		// (updateInboundRequestStatus). campaignIngestFeedback is a builtin,
		// which any signed-in client's query can name (@sdk has no engine
		// effect), and it was gated by configuration alone. It now refuses
		// every call that did not arrive with internal origin before it reads
		// the row, and it takes the source, the body and the signature verdict
		// from the staged row, never from an argument
		// (component/campaigns/feedback_parse_test.go).
		"component/campaigns": "campaign drain worker, tracking endpoints, consent writers and the feedback ingester -- server-initiated; every write it stamps for is @serverOnly, and the ingester refuses every call without internal origin (memql#4820, epic memql#5477)",
		// The proving suite's row writer (epic memql#4993, design section G).
		// SERVER-INITIATED with no request anywhere near it: its only caller is
		// cmd/memql-bench, a CI-lane binary run from a workflow step, and the
		// context it stamps is built from context.Background() plus a synthetic
		// cluster actor. There is no inbound request to derive one from.
		//
		// The stamp is not a widening. It is for exactly two mutations,
		// createBenchRun and createBenchSample, both @serverOnly and both bound
		// to a @rowAuthz(clusterOwner, rankFloor="admin") concept -- whose WRITE
		// rule is still plain clusterOwner, because memql#5216's floor relaxes
		// the READ only -- and @serverOnly is the point
		// rather than a precaution here, because README and docs/public carry
		// published claims checked against these rows by
		// TestPublishedClaimsRestOnAScorecardNumber. A client-reachable write
		// would be a primitive for forging the numbers the product is sold on.
		//
		// Without the stamp the function validator refuses those writes with ONE
		// WARN and nothing above it hears: the suite would report a clean run
		// and the published record would stay permanently empty.
		//
		// THE LEARNED-PROCEDURE LIFECYCLES ADD THREE USES (epic memql#5408,
		// memql#5413), each server-initiated from the same binary and each the
		// only way the platform itself does the thing:
		//   - createLadderPolicy, @serverOnly behind a cluster-owner write rule:
		//     the ladder's values a lifecycle scenario climbs under, written
		//     before its first goal and put back to the SEEDED defaults after
		//     its last (procedure_harness.go), so no later scenario inherits
		//     them. The seed materializer is the only other writer.
		//   - workApprovalById, the @serverOnly read of one approval: a decided
		//     promotion leaves its owner's pending list, and this is the read
		//     that answers what it became. A read, inline, one row.
		//   - the promotion decision (integrations/procedure DecidePromotion),
		//     called as onProcedurePromotionDecided's maintenance principal
		//     under the internal origin the automation runtime gives every
		//     automation from the registered tree -- the one call here whose
		//     stamped context flows into further calls, exactly as the
		//     automation's does in production.
		"component/proving": "the proving suite's benchmark row writer, and a procedure lifecycle's ladder values, approval read-back and promotion decision -- server-initiated from a CI binary; every construct it stamps for is @serverOnly or cluster-principal-only (memql#4993, memql#5413)",
		// The work spine's journal for SERVER-STARTED passes (epic
		// memql#4970, spec section G). SERVER-INITIATED: its one caller today
		// is the Library's file analysis pass, which runs on a detached
		// goroutine over context.Background() with the file owner's actor --
		// there is no request in scope by the time it begins.
		//
		// It is a package rather than a few calls in integrations/library
		// precisely because of the standard this list sets. That package also
		// serves request-derived paths (libraryTrainFile runs under the
		// CALLER's actor), so an entry for it would put the stamp within
		// reach of a caller-scoped read; this package exists for one
		// operation family, and every call site in it is downstream of one
		// gate -- Begin refuses a blank owner, so no row is ever written
		// under an actor that could read nothing back. That precondition is
		// asserted rather than stated:
		// component/workjournal/internal_origin_precondition_test.go.
		//
		// The stamp is not a widening: goal, run and step have only
		// @serverOnly writers, origin defaults to CLIENT, and the function
		// validator refuses an unstamped @serverOnly write with a WARN -- so
		// without it every analysis would report itself complete while the
		// Training app's feed stayed permanently empty.
		"component/workjournal": "the work spine's journal for server-started passes -- server-initiated; its goal, run and step writers are all @serverOnly and refused without it (memql#4970)",
		// The capability graph's three @serverOnly writers -- setSkillScripts,
		// proposeSkillEdge, commitSkillEdge (epic memql#4970, spec section C).
		// SERVER-INITIATED: an edge is EVIDENCE the engine gathered from runs
		// it executed, and a script list names the executables a skill may
		// ship to somebody's machine, so neither is a thing a request should
		// be able to write.
		//
		// It is this package rather than its two callers for the standard
		// this list sets. `integrations/planner` is large and full of
		// request-derived paths; `integrations/skills` serves the
		// caller-scoped Library reads runScript makes. An entry for either
		// would put the stamp within reach of code that has nothing to do
		// with these three writes. `writer.go` is the operation family and
		// `selection.go` beside it holds no engine at all.
		"component/skills":     "the capability graph's three @serverOnly writers -- server-initiated evidence and executable lists, refused without the stamp (memql#4970)",
		"component/emailrules": "event-email rule generation, activation and firing -- server-initiated; the callers are the authoring pipeline and an authored automation, and the authoring writes it stamps for -- the rule's bundle, its construct and their two gate verdicts -- are @serverOnly, as are the rule's own records (memql#4829, memql#6022)",
		// The email statistics rollup (the 2026-11-08 statistics design, D10).
		// SERVER-INITIATED: its one caller is the emailStatisticsRollupSweep
		// automation's maintenance principal, which handleRollup checks before
		// anything is read, and no request reaches it. The stamp is in ONE
		// place, runRollup, and it is for READS only: the three source walks
		// and the two attribution lookups, all @serverOnly, so without it every
		// run is refused and every email figure reads as not measured. Nothing
		// it reads leaves the package except as keyed facts in its own table.
		"component/emailstats": "the email statistics rollup -- server-initiated under the emailStatisticsRollupSweep maintenance principal, checked before the walk; one stamp, for its five @serverOnly reads (three source walks and two attribution lookups), and it writes only its own fact and watermark tables",
		// The store statistics rollup (the 2026-11-11 store statistics
		// design). SERVER-INITIATED: its one caller is the
		// storeStatisticsRollupSweep automation's maintenance principal, which
		// handleRollup checks -- with internal origin -- before anything is
		// read, and no request reaches it. The stamp is in ONE place,
		// walkContext, and unlike the inline stamps above it is carried: the
		// run stamps its context once, and that context is the one the
		// stores read, the seams (the store's shop and verdict reads, the
		// walk's reads) and writeTx are handed. The package writes only its
		// own store_sales_* tables, through writeTx.
		"component/storestats": "the store statistics rollup -- server-initiated under the storeStatisticsRollupSweep maintenance principal, checked with internal origin before anything is read; one stamp, in walkContext, whose context the run carries into the stores read, the seams and writeTx; it writes only its own store_sales_* tables",
		// The custom-domain reconciliation sweep (epic memql#4805). SERVER-
		// INITIATED, and not one of the request-derived exceptions: the caller
		// is a scheduled automation, not an HTTP handler, and the six writes it
		// stamps for are the engine's own account of what it saw in DNS and at
		// the API server.
		//
		// The stamp is not a widening. Every one of those mutations is
		// @serverOnly over a clusterOwner-tier concept, so what internal origin
		// buys is the ability to call them AT ALL -- origin defaults to CLIENT
		// and the function validator refuses. Without it the sweep fails every
		// write with a WARN in the log and every binding sits in `pending_dns`
		// forever, which is the shape of bug that survives a release.
		//
		// It is deliberately NOT stamped on the two reads the `customDomainAdd`
		// capability makes: those run under the CALLER's own actor
		// (Store.callerRows), because "which deployables may YOU act on" is a
		// different question from "which exist", and stamping there would hand
		// a caller-scoped read the engine's escape.
		"integrations/customdomain": "the custom-domain reconciliation sweep, server-initiated; its six @serverOnly writers are refused without it",
		// integrations/sitepreview mints a storefront preview and records what
		// the engine observed of one (epic memql#5531). Its three @serverOnly
		// writers -- createSitePreviewGrant, recordSitePreviewObservation and
		// the edge's touch -- are refused without the stamp, because origin
		// defaults to CLIENT and the function validator answers with a WARN in
		// the log and the row silently not appearing.
		//
		// THE STAMP DOES NOT TOUCH THE ACTOR, and that is what bounds it. The
		// grant is written under the CALLER's own identity, so
		// createSitePreviewGrant stamps ownerUserId from actor.userId and the
		// composite owner tier still decides every row -- a caller can only
		// ever write a preview that is their own. Writing under a synthetic
		// actor instead would produce a grant owned by the deployment and hide
		// every operator's own previews from them.
		//
		// It is deliberately NOT stamped on the site and store reads the
		// capabilities make, for integrations/customdomain's reason exactly:
		// those run under the caller and ARE the authorization check, and
		// stamping there would hand a caller-scoped read the engine's escape.
		// The one system-actor read in the package (the open-preview index the
		// passive order observation walks) is a clusterOwner-tier read that
		// answers nobody's question but the cluster's.
		"integrations/sitepreview": "the preview mint and the observation recorder -- server-initiated, three @serverOnly writers refused without it, and the actor is never touched so the composite owner tier still decides every row (epic memql#5531)",
		// integrations/siteaccess is every read and write of a deployable's
		// access codes and the sessions they open (design record 2026-10-29).
		// Its six builtins are what a person calls, and each has passed the part
		// and the organization gate before this runs; the constructs beneath them
		// are @serverOnly, and both concepts are unreadable by a client whatever
		// the tier says (clientUnreadableConcepts), so without the stamp every
		// read answers nothing and every write is refused. The feature would be
		// inert, with an empty panel to show for it.
		//
		// THE ACTOR IS WHAT BOUNDS IT, and there are three, which store.go's file
		// note sets out. The reads that authorize an operator's act keep the
		// CALLER'S actor untouched, so the composite tier still decides every row
		// of a code, and the site and package reads are deliberately NOT stamped:
		// they run under the caller and ARE the authorization check. The store's
		// own reads and updates, every session read among them, run as THE CLUSTER
		// ACTING, because a row's current owner must not decide anything: they
		// answer for anybody who reaches them, so nothing reaches them but an act
		// that has been authorized and the bff's handler, which has compared the
		// edge's stamp with the site's own owner. The two creates run as the SITE'S
		// owner, so a row is stamped with the site's owner at birth and never the
		// operator's. The bff's access handler reaches the same store through an
		// interface, because component/server may not stamp internal origin itself.
		"packs/reviewspack":       "reviews moderation writes -- REQUEST-DERIVED. A builtin computes and does not write, so each judging builtin (reviewsDecide, reviewsUpdateSettings, reviewsSetPublicDisplay, reviewsSubmitFromLink, reviewsIssueRequest, reviewsEraseReviewer, reviewsNotifyModerator, reviewsSendDueRequests) runs one @serverOnly pack mutation (appendReviewDecision, putReviewSettings, putReview, putReviewRequest) through writer.go's engineWriter, whose single INLINE stamp is the argument to that one Execute. On the shopper path the stamp follows the link check (the token's request found on this store, for this product, unexpired, its review still changeable); reviewsIssueRequest refuses every caller who is not a cluster operator before it reads; reviewsEraseReviewer refuses everyone but the store's named owner before it writes; reviewsNotifyModerator and reviewsSendDueRequests act only for a caller that already arrived with internal origin (the store's trusted automation), refusing every other call before they read. Every refusal -- no signed-in person, the cluster's own operators deciding a store's review, an unreadable review, a stale revision, an illegal decision, a moderator naming the removal approver, an approver who cannot moderate the store, a non-operator creating a store's settings -- happens BEFORE the writer is reached, which decide_test.go and settings_test.go assert with a writer that fails any refused call that wrote. THE STAMP ESCAPES THE ROW GATE (a write at internal origin is not owner-checked), so the builtin's own check above, made before the stamp, is the only check its write gets: the caller's actor still runs the mutation, and nothing in the engine asks whether this caller may write this row (server_written_db_test.go TestEachWritingBuiltinRefusesBeforeItWritesAndWritesNothing). EVERY CONCEPT THE PACK DECLARES IS @serverWritten (review, reviewDecision, reviewRequest, reviewSettings, moderationAction), so this stamp is the only way a CLIENT's request writes any of its rows: the public insert() never consults a mutation's @serverOnly, and without the annotation the store's own people could write a decision that publishes, a link carrying a token they chose, a review in a buyer's name or settings naming another address around every check above. The engine's own trusted writers still write them, and the annotation does not change that: a step of an automation in the loaded DSL tree and a DSL seed (both at internal origin), transferRowOwnership (a cluster owner's act), and the pack's erasure by direct SQL. The one READ it stamps is a person's user row in the verdict reviewsPeople and the removal-approver check share (reads.go canModerate): through @serverOnly userByIdSystem, INLINE on that one read, as the deployment (system actor) -- for each member of the store's organization (moderatorsIn), or for the one person a settings write names as approver once their own memberships put them in it (moderatorNamed) -- reached only once the organization gate admitted a caller holding the reviews part in the store's organization (and, for the approver, writeSettings' own rule admitted them to name one) and the site was checked to serve the store; nothing of the row but the person's id, name and address leaves (reads_test.go, settings_test.go, live_people_e2e_test.go)",
		"packs/wholesalepack":     "wholesale writes -- REQUEST-DERIVED and automation-run. Each judging builtin runs one @serverOnly pack mutation through reader.go's engineWriter, whose single INLINE stamp is the argument to that one Execute. THE STAMP ESCAPES THE ROW GATE (a write at internal origin is not owner-checked), so each builtin authorizes its caller itself before the write: wholesaleSubmitApplication checks the store's applicationsOpen, establishes the id absent and fences its write on row-absent, so no application is written over (write_authz_db_test.go); wholesaleRecordDecision is gated by the wholesale part, judged by the organization gate against the application's organization, refuses a caller who is not a signed-in person and the cluster's own operators before it reads (the decider is always the caller), and reads the application under the caller, so a caller who cannot read it cannot decide it (application_test.go, access_db_test.go); wholesaleRetryAccess is gated by the part against the application's organization and reads the application under the caller before the decision log and the entitlement row decide whether there is access to retry (application_test.go, access_db_test.go); wholesaleUpdateSettings is gated by the part against the site's organization, checks the site serves the store (siteForStore) and refuses a store with no settings row before it writes, keeping the row's owner, organization and site (application_test.go); wholesaleSetSettings admits only internal origin or a cluster operator, never the part, refusing everyone else before it reads; it keeps an existing row's owner, and a new row's owner is the named site's owner (the site checked to serve the store) or else the one owner of the deployables bound to the store, two owners or none refused (application_test.go, write_authz_db_test.go, access_db_test.go); wholesaleProvisionEntitlement and wholesaleRevokeEntitlement act only for a caller that already arrived with internal origin, refusing every other call before they read (entitlement_test.go); wholesaleBackfillAccounts admits only internal origin or a cluster operator, refusing everyone else before it reads, and never rewrites a row already tied (account_db_test.go); wholesalePublishDocument is gated by the part against the site's organization, refuses a kind, label or body out of bounds and a caller who is not a signed-in person before it reads, checks the site serves the store (siteForStore), and only ever appends a new document version at an id the engine generates, never writing over a row, as the site's owner (documents_test.go, documents_db_test.go). wholesaleAcceptTerms carries no capability -- the token is the authority, and the shopper path borrows the site owner's unranked authority -- so THE SHOPPER PATH'S LINK CHECK PRECEDES THE ACCEPTANCE WRITE: the token's hash must match a link of the store the call names, read under the caller (a token of another store, a replaced one or one the caller cannot read is one refusal), the link unused and unexpired and its application still submitted, before anything is read as the deployment; then an existing acceptance refuses, the boxes, the name and the fingerprints are checked, and the fingerprints must be the current terms and MAP versions' (ruling 49); the acceptance is written at its derived id fenced on row-absent, and only then the link the token named is written again with its usedAt (links_test.go, acceptance_db_test.go). A link's own row is written by mintLink, reached only from the resolver that mails it, as the application's merchant. EVERY CONCEPT THE PACK DECLARES IS @serverWritten (ruling 50), so this one stamp is the only way any of its rows is written: the public insert() never consults a mutation's @serverOnly, and without the annotation a client could write an acceptance, a link carrying a token it chose, a decision or a document version around every check above (serverwritten_db_test.go). The writer's Insert is the same one stamp as its Write: both run reader.go's engineWriter.execute. THE CALLER'S STAMP: entitlement.go's engineCaller stamps internal origin INLINE on its one Execute, the call of the one builtin an entitlement adapter names (always rendered with the builtin keyword, so never a mutation); the two shipped adapters name only the Shopify wholesale builtins shopifyProvisionWholesale, shopifyRevokeWholesale, shopifyTagWholesaleCustomer and shopifyUntagWholesaleCustomer, which admit internal origin only beside the wholesale pack's mark (auth.ContextWithPackCaller, set on the same one Execute and guarded by TestOnlyAllowlistedPackagesMarkAPackCaller), because the automation executor stamps internal origin on every package's steps (integrations/shopify requireWholesaleCaller); it wraps that one builtin call and nothing else, and comes AFTER the pack's own checks: the only path to it is applyEntitlement, reached from wholesaleProvisionEntitlement and wholesaleRevokeEntitlement, which act only for a caller already at internal origin, and from wholesaleRetryAccess, gated by the part against the application's organization and reading the application under the caller; applyEntitlement then lets the decision log decide that an approved application is provisioned or a revoked one taken back before any route is called (entitlement_test.go TestTheCallerStampsInternalOriginOnItsOneCall, access_db_test.go). THE ROW LANE'S TWO CALLS (U9): the applicant's emails go through the transactional row lane's builtins, which admit internal origin only. The send, campaignSendRowMessage, goes through the same engineCaller.Call stamp, as the store's merchant (the person who owns the site that serves the store at that moment, never the owner the application or the settings row names; the one person the sender is read as and the send is made as: email.go asStoreMerchant), and is reached only from wholesaleSendTermsEmail and wholesaleSendBuyerEmail, which act only for a caller already at internal origin (the store's automation), refusing every other call before they read, and from wholesaleResendEmail, gated by the part against the application's organization, refusing the cluster's operators and a caller with no signed-in person before it reads and reading the application under the caller before the store's settings and the email rows decide the email is due (email_test.go, email_db_test.go); the call names a row and never an address, and the lane asks the pack's own resolver for the applicant when it hands the message over -- the one place a link is minted. The status read, campaignRowMessageStatus, is engineCaller.CallRows' one INLINE stamp, on its one Execute, always naming the application's organization and its own email rows' request ids, and reached only from wholesaleGet and wholesaleExportStore after the organization gate admitted a caller holding the part and the caller's own read returned the application (or the store's applications), from wholesaleResendEmail after its own checks above, and from the two sends answering an attempt already recorded, after their internal-origin check; nothing of the delivery but its status, skip reason and that reason's sentence, provider status and time leaves (email_test.go TestTheApplicationShowsItsEmailsAndTheResendActs, TestADeferredEmailTheLaneSentReadsSentOnThePageAndInTheExport, email_db_test.go). The sender read, campaignRowSender, is the same CallRows stamp, made as the store's merchant, reached from wholesaleStoreSettings after the organization gate admitted a caller holding the part and the site was checked to serve the store, from the two sends and wholesaleResendEmail after their own checks above, and from wholesaleGet -- after the gate admitted the caller and the caller's own read returned the application -- to say whether a resend would be accepted, naming the store's organization and its chosen sender; it answers the sender's name and address or a sentence, and nothing of any applicant (email_test.go TestTheSettingsAnswerTheSenderAsTheEmailsGoOutAs, TestAStoresEmailsAreSentAsThePersonWhoOwnsItsSiteNow). The staff notice, wholesaleNotifyStaff, stamps nothing of its own: it acts only for a caller already at internal origin, reads the outbox row by its request id under that origin (a fresh read), and stages through engineWriter's one stamp, fenced on no row at the request id (notify.go). The READS it stamps are two. The backfill's walk: @serverOnly applicationsForBackfill, INLINE on that one read, as the system actor, reached only once the caller was admitted (backfill.go). And a person's user row for the name the Wholesale section shows beside a decision or an added application (decidedByName, addedByName): @serverOnly userByIdSystem, INLINE on that one read, as the deployment (system actor), in wholesaleGet and wholesaleDecisionLog only once the organization gate admitted a caller holding the wholesale part (or a cluster operator), the decision log's site checked to serve the store (siteForStore), and the caller's own read returned the application; nothing of the row but the person's name leaves, and a person not found has an empty name (reads.go peopleNames, reads_test.go, reads_db_test.go).",
		"integrations/siteaccess": "deployable access codes -- the builtins' reads and writes over rows no client reads, each past the part and the organization gate; a code's reads for an act keep the caller's actor so the tier decides, the store's own reads and updates run as the cluster acting so a row's owner decides nothing, the two creates run as the site's owner, and the site read that authorizes an act is never stamped (design record 2026-10-29)",
		// integrations/vendorkeys is every read and write of a person's API
		// keys (design record 2026-11-21-vendor-accounts-and-api-keys). Both
		// concepts are @serverWritten and on clientUnreadableConcepts, and
		// every construct beneath the builtins is @serverOnly, so without the
		// stamp every read answers nothing and every write is refused.
		//
		// THE ACTOR IS WHAT BOUNDS IT (store.go's file note). Every read runs
		// as THE CLUSTER ACTING, because the readers that matter are not the
		// row's owner: the resolver finding a key somebody LENT to the person
		// a call is for, the request unsealing that key, and the daily check,
		// which has no person. So no read here authorizes anything: who may
		// see or change a key is decided before the store is reached, by the
		// resolver for a call (the rule in resolver.go) and by the builtins
		// for a person. The two writes that stamp a fact from the actor, whose
		// key it is and who lent it, run as the key's OWNER.
		"integrations/vendorkeys": "API keys -- the key builtins' and the account resolver's reads and writes over rows no client reads; every read runs as the cluster acting and authorizes nothing, the resolver and the builtins decide who may use or see a key before the store is reached, and a create or a change of lending runs as the key's owner so the row says whose it is (design record 2026-11-21-vendor-accounts-and-api-keys)",
		// integrations/calls is every read and write of the generic calls capability's
		// rows (dsl/calls). Every v1:calls concept is @serverWritten and on
		// clientUnreadableConcepts, and every construct beneath the five builtins is
		// @serverOnly, so without the stamp no row is written and no read answers: the
		// capability would be inert.
		//
		// THE ACTOR IS WHAT BOUNDS IT, and store.go's file note sets out the three. A
		// site's rows (a key, the site's limits) are read and written as the SITE'S
		// OWNER, so a row is the owner's at birth; the cluster's rows (media servers)
		// and the sealed secrets as THE CLUSTER ACTING, a synthetic actor no request can
		// be. The site read that judges a person, and the switch's write of the site
		// row, are deliberately NOT stamped: they run under the caller and ARE the
		// check.
		//
		// The SERVER-INITIATED half is the media bootstrap at boot, which no request
		// reaches, and reconciliation (reconcile.go): the callsReconcile builtin runs only
		// for the engine's own reconcileCalls automation at internal origin, refusing
		// every other caller before it reads (reconcile_db_test.go), and reads the open
		// rooms through the media servers as the system actor and each room's rows as
		// the owner the room row names. The transcripts' close-and-send pass
		// (transcript_delivery.go) is server-initiated the same way: callsTranscriptsDeliver
		// and callsTranscriptPurged run only for the engine's own deliverCallTranscripts
		// automation at internal origin (transcript_delivery_db_test.go), read the due
		// transcript states as the system actor, and each call's rows as the owner its
		// state names. The REQUEST-DERIVED half is the four operator
		// builtins, and what each has checked before it stamps differs
		// (operator_db_test.go holds each):
		//   - callsTestKeyCreate and callsPolicySet: the part, judged in the named
		//     site's organization; a signed-in person and no run; the site read under
		//     the caller, with an owner. Then the site owner's rows, as the owner.
		//   - callsSiteEnable: the same checks, and it stamps NOTHING: its one write is
		//     the site row, under the caller, through updateSiteCalls' own gates.
		//   - callsMediaServers: the part, and then a cluster owner and nobody else,
		//     checked in the handler, since the part may be granted through any
		//     organization; it reads the cluster's servers as the system actor.
		//
		// The calls SERVICE (service.go, rooms.go, schedule.go) is the visitor's half: a
		// person holding a key, a session or a call's link, with no MemQL identity. It
		// stamps to look the presented secret up -- by its digest, on the one deployable
		// it was handed, as that deployable's owner, after the secret's shape was checked
		// -- and to write that deployable's calls rows as its owner once a secret
		// resolved; a deployable and owner that do not belong together resolve nothing.
		// Booking, moving and cancelling a call act only for a session a key opened, on
		// that key's own bookings; a host control only for a session whose seat is a
		// host seat in the call now, on that call's own seats (host_db_test.go). A media
		// server's load is read as the system actor,
		// counted and never returned, and so are a deployable's custom domains, of which
		// only the live hostname a booked call's links are built on leaves
		// (service_db_test.go, schedule_db_test.go).
		"integrations/calls": "the calls capability -- server-initiated (the media bootstrap at boot) and request-derived: callsTestKeyCreate and callsPolicySet stamp only after the part judged in the site's organization, a person check and the site read under the caller, and write as the site's owner; callsMediaServers stamps only for a cluster owner and reads as the system actor; callsSiteEnable stamps nothing and writes the site under the caller; the calls service stamps to look a presented key, session or link up by its digest on the named deployable as its owner, writes that deployable's calls rows as the owner only once one resolved (a booking only for a session its own key opened, a host control only for a host seat in the call), reads a media server's load as the system actor without returning it, and reads the deployable's custom domains as the system actor for the one live hostname its links are built on; callsReconcile stamps only for the engine's own reconcileCalls automation, reads the open rooms through the media servers as the system actor and writes each room's rows as the owner the room names; callsTranscriptsDeliver and callsTranscriptPurged stamp only for the engine's own deliverCallTranscripts automation, read the due transcript states (or one by id) as the system actor and read and write each call's transcript, deliveries and mail receipts as the owner its state names",
		// component/edge records that it HONOURED a preview grant
		// (touchSitePreviewGrant, @serverOnly). The edge already reads the
		// site, the custom domain, the account door, the bound store and the
		// grant itself under its own synthetic cluster-owner actor; this is
		// the one WRITE it makes, it writes one timestamp on a row it just
		// resolved, and it is throttled to at most one per grant per minute
		// and run detached from the request. `lastSeenAt` is the deployment's
		// own observation of its own serving path, which is exactly what a
		// client-writable field could not be.
		"component/edge": "the preview grant's lastSeenAt -- the deployment's own record that it served a preview, one @serverOnly write on a row the edge just resolved (epic memql#5531)",
		// integrations/groups writes v1:identity:group and
		// v1:identity:groupMembership, which are UNOWNED rows (epic
		// memql#5165 D2): no principal owns them, so a client-origin write
		// has no owned tier to pass through and is refused with the row
		// silently not moving. The two writers are @serverOnly for the same
		// reason. ONE STAMPING SITE for the rows, in store.go's
		// SystemActorContext, and every capability is downstream of guards.go
		// -- the caller's own capability and rank are checked against their
		// AccessContext before anything here writes, which is what bounds the
		// stamp. A SECOND, in audit.go, on the one createAuditEvent each
		// decision writes: auditEvent's create admits a cluster owner or
		// server code (memql#5624), and an admin managing groups is neither.
		"integrations/groups": "the group and membership writers -- their rows are unowned, so a client-origin write has no tier to pass through; one stamping site, downstream of the per-caller capability and rank guards (epic memql#5165)",
		// integrations/accounts: the account export and the move of rows
		// between accounts (design record 2026-11-12-account-export-design).
		// REQUEST-DERIVED. Three stamps, each the argument of one Execute and
		// handed to nothing else:
		//   - export_builtins.go's writeAudit and move_builtins.go's
		//     writeMoveAudit, on the one createAuditEvent an act writes.
		//     auditEvent's create admits a cluster owner or server code
		//     (memql#5624), and a developer exporting or moving rows is
		//     neither. An event is written AFTER the act it records. Every
		//     act is behind its part, which the engine checks before the
		//     handler runs (execute app:accounts/export, app:accounts/move),
		//     and behind auth.RequirePersonSession, its handler's first line;
		//     the download's record is written by the route after its own
		//     person, part and file checks. The actor an event names is the
		//     caller's, unchanged. What a caller chose of its detail is a
		//     note of at most 500 characters and 200 of a Range header. The
		//     same write records an export a node ended, under the system
		//     actor, with no request behind it.
		//   - export_notice.go's activeOwnerEmails, on a fixed statement with
		//     no argument of the caller's: activeUsers(role: "owner"),
		//     @serverOnly, read once an export's start is committed so every
		//     owner is told. Its answer goes to the email sender and never to
		//     the caller.
		// integrations/accounts/internal_origin_db_test.go holds the stamps to
		// those two statements and drives the callers the person gate
		// refuses, who reach the engine with no statement at all.
		"integrations/accounts": "the account export's and the row move's audit event, and the owners' addresses for the email an export's start sends -- REQUEST-DERIVED; three inline stamps: the two createAuditEvent writes, each downstream of the part and of auth.RequirePersonSession and after the act it records, with the caller's actor unchanged, and one fixed @serverOnly read whose answer goes only to the email sender (asserted by integrations/accounts/internal_origin_db_test.go)",
		// REQUEST-DERIVED, and the FOURTH exception. Ownership transfer
		// (memql#4838): one stamp, in reassignRow, on the single Execute that
		// writes the new owner onto one row.
		//
		// WHY IT CANNOT USE THE CLUSTER-OWNER ESCAPE INSTEAD, which is the
		// obvious alternative and would need no entry here. It would work
		// today and stop working exactly when this feature is needed: the
		// rank-strict tier WITHDRAWS that escape for a peer-owned row (epic
		// memql#4832, D3), and a peer-owned row an owner cannot write is the
		// only reason transfer exists. The failure would be a transfer that
		// silently moves nothing on the one concept that required it.
		//
		// WHY THE REQUEST-DERIVED SHAPE IS THE SAFE ONE HERE, on the same
		// terms as component/identity/adminops above: every path that reaches
		// the stamp is downstream of the cluster-owner gate in the SAME
		// function (handleTransferRowOwnership refuses a non-owner before any
		// row is read), and the stamp is applied INLINE as the argument to one
		// Execute, so the marked context dies at that call. That precondition
		// is asserted rather than asserted-in-prose:
		// integrations/identity/internal_origin_precondition_test.go.
		//
		// The audit write beside it is not stamped and needs no stamp: the
		// caller is a cluster owner by the gate above, which is the audience
		// auditEvent's create admits (memql#5624).
		"integrations/identity": "ownership transfer (memql#4838) -- one inline stamp, downstream of a cluster-owner gate; rank-strict withdraws the cluster-owner escape it would otherwise use",
		// REQUEST-DERIVED, and the same shape as the two above. The three role
		// builtins (epic memql#5166) write through `createRole` and
		// `createCapability`, which became @serverOnly in the same epic
		// precisely so these guarded handlers are the only way in -- so the
		// stamp is not a widening, it is what makes the narrowing possible.
		//
		// WHY IT IS SAFE HERE, on the same terms: every path that reaches a
		// stamp is downstream of a capability check in the SAME function
		// (handleRoleCreate refuses a caller without `create` on `role` before
		// anything is read), the stamp is applied INLINE as the argument to one
		// Execute, and it dies at that call. The guards it is downstream of are
		// the whole product of the file -- rank strictly below the creator, a
		// rank no rung holds, a slug no role or alias claims, every grant one
		// the caller holds -- and each has a test asserting its refusal code.
		//
		// The audit write beside them IS stamped (memql#5624), inline on the
		// one createAuditEvent auditRole and auditGrant compose. It was left
		// unstamped on the belief that the concept's tier admitted the caller;
		// nothing judged a create on that tier then, and now the judge admits
		// a cluster owner or server code -- and the admins who author roles
		// and grants are neither.
		"integrations/rbac": "role authoring (epic memql#5166) -- inline stamps on the three role builtins, each downstream of a create/update-on-role capability check in the same function; createRole and createCapability are @serverOnly so this IS the guarded path",
		// REQUEST-DERIVED, and the THIRD exception. The redeem path
		// (component/identity/http/webauthn_recovery.go) calls Store.Resolve on
		// an UNAUTHENTICATED request context -- the shape call_origin.go warns
		// about in as many words. The other two callers are plainly
		// server-initiated: the boot invariant and `memql recovery-key claim`,
		// neither with a request in scope.
		//
		// Added because the ENTIRE break-glass surface is @serverOnly -- both
		// reads and all four writes -- and the store stamped none of it, so
		// every call was refused and the credential was inert. Not degraded:
		// no cluster minted an owner recovery key, claim exited 1, and redeem
		// could not resolve a presented key. Every gate was green while that
		// was true, which is why TestEveryGoCallerOfAServerOnlyConstructStampsInternalOrigin
		// (test/dslconformance) now asks the converse question this list
		// cannot: not "may this package stamp" but "does the caller that MUST
		// stamp actually do so".
		//
		// What earns the exception is the ARGUMENT, and it is a different
		// argument from workertoken's below -- so it gets a different check,
		// not a copied one:
		//   - recoveryKeyByHash filters on a DIGEST of a secret the caller had
		//     to present, and Resolve computes that digest itself rather than
		//     accepting one. Naming a row is a possession proof, not an
		//     identifier a caller can choose; there is nothing to enumerate.
		//     That is why this needs no analogue of
		//     component/grpc/worker_token_caller_scope_test.go -- there is no
		//     caller-supplied id to scope.
		//   - activeRecoveryKeys DOES take a caller-supplied userId, and no
		//     wire path reaches it: the invariant and the CLI resolve the owner
		//     themselves, and adminops.RotateRecoveryKey sits downstream of the
		//     owner/admin gate asserted by component/identity/adminops/gate_test.go.
		//   - The rows carry no directory PII -- a recovery-key row is a hash,
		//     a binding and some timestamps. Never the plaintext: Row has
		//     nowhere to put one.
		//
		// The stamp lands on a context scoped to ONE call and is structurally
		// unable to escape: executeServerOnly returns a RESULT, never a
		// context, so no later frame can inherit the mark. Pinned by
		// component/identity/recoverykey/store_internal_origin_test.go, which
		// drives all six operations with a client-origin context, and by
		// component/memql's TestRecoveryKeyConstructsAreServerOnlyAndInternalOriginPasses,
		// which asserts the engine refuses client origin and admits internal.
		// A CONNECTOR, and the first of that class (epic memql#4378). The
		// argument is different from every entry above and is worth stating
		// rather than borrowing.
		//
		// Every v1:shopify:* concept declares @origin("shopify"), which makes
		// each a MIRROR: the engine refuses every write to one that does not
		// come from the shopify connector. Since memql#4389 the connector
		// generates no mutations at all -- the runtime performs mirror
		// writes from the MirrorWrites it returns -- so what needs internal
		// origin here is the raw insert that write renders, plus the
		// @serverOnly store and compliance-queue mutations the connector
		// owns outright.
		//
		// SERVER-INITIATED, with no request in scope. A Shopify webhook is
		// STAGED as a v1:platform:inboundRequest row by the HTTP edge and
		// worked afterwards by an automation; the connector never sees the
		// request, only the row. The scheduled reconcile has no request at
		// all.
		//
		// WHAT THE STAMP CAN REACH IS BOUNDED BY THE MIRROR, NOT ONLY BY THE
		// STAMP, which is what makes this narrower than the entries above:
		// connectorContext stamps the CONNECTOR ACTOR alongside it, and that
		// actor is admitted by row admission to the concepts naming
		// "shopify" and to nothing else -- including the undeclared concepts
		// that admit everyone.
		//
		// THAT BOUND USED TO BE TRIVIAL AND IS NOT ANY MORE, and saying so is
		// the point of this paragraph rather than leaving the old sentence
		// standing. J0 shipped a three-field product index -- handle,
		// availableForSale, present -- so a leaked context reached nothing
		// anyone would want. memql#4389 mirrors 65 Shopify types and four
		// commerce origins, and v1:shopify:customer is in that set. The
		// justification is therefore no longer "the data is trivial". It is
		// that the reach is exactly the data this connector already pulls
		// from Shopify under an Admin token it already holds, and not one row
		// beyond it: a leaked stamp buys nothing the connector's own
		// credential did not already buy, and buys it nowhere else in the
		// graph.
		//
		// The stamp is applied inline on a context this package constructs
		// and dies at the one Execute it is passed to.
		// The DATA-ORIGINS RUNTIME (epic memql#4378). Server-initiated on
		// every path, with no request in scope on any of them:
		//
		//   - the outbox drain worker is a poll loop on a timer;
		//   - the backfill and reconciliation runners are operator- or
		//     schedule-driven;
		//   - the inbound dispatcher works a v1:platform:inboundRequest ROW
		//     that the HTTP edge staged and an automation handed over BY ID.
		//     It never sees the request -- by the time it runs, the signature
		//     has been checked, the body has been persisted, and the socket
		//     is long closed.
		//
		// "Handed over" is ENFORCED, not assumed (epic memql#5477).
		// datasyncDispatchInbound is a builtin, which any signed-in client's
		// query can name (@sdk has no engine effect), and it used to take the
		// source, the body, the headers and the verifying tier as arguments,
		// so whatever reached it chose the delivery a connector applied. It
		// refuses every call that did not arrive with internal origin before
		// it reads anything, and takes no delivery from its caller at all: it
		// is handed the staged row's id and reads the row itself, under the
		// operator identity below, refusing a claimed row another tier or no
		// secret verified (component/datasync/inbound_test.go, and end to end
		// through Execute in test/inboundhop).
		//
		// What it stamps for: its own bookkeeping. The outbox queue and the
		// health timeline are clusterOwner-tier concepts whose mutations are
		// @serverOnly precisely because they belong to the deployment rather
		// than to any user, so the runtime has to present internal origin to
		// write the rows it exists to write. The stamp is applied in ONE
		// place -- OperatorContext, alongside the operator AccessContext --
		// on a context this package constructs per call. The same stamp
		// covers the staged inbound row's handling state
		// (updateInboundRequestStatus, @serverOnly since the memql#5707
		// follow-up): the dispatcher records what it did with a delivery it
		// worked, which no client may rewrite.
		//
		// Mirror writes do NOT go through it. Those run under the CONNECTOR
		// actor, a narrower credential admitted only to the concepts naming
		// that connector; the two are stamped separately and the call sites
		// say which is in scope.
		"component/datasync": "the data-origins runtime -- server-initiated bookkeeping over its own clusterOwner-tier queue and health rows, and the handling stamp on a staged inbound row it worked (updateInboundRequestStatus, @serverOnly), the dispatch builtin refusing every call without internal origin and reading its delivery from the staged row; mirror writes use the narrower connector actor instead (epic memql#4378, epic memql#5477)",
		// The RELEASE CUTTER (epic memql#4434). REQUEST-DERIVED, and the
		// fourth exception -- stated rather than borrowed, because the caller
		// here is neither a connector nor a boot path: it is a signed-in human
		// clicking a button in the portal, which is the shape call_origin.go
		// warns about in as many words.
		//
		// WHAT EARNS IT is a precondition that is ASSERTED rather than merely
		// stated here: every path that reaches the stamp is downstream of the
		// Go owner wall, in the same function, before any network call. That
		// is the adminops shape, and it gets the adminops treatment --
		// integrations/release/owner_wall_test.go drives a non-owner actor
		// through both capabilities and asserts the engine is never reached,
		// against a REAL engine actor rather than a mock.
		//
		// WHAT IT REACHES is narrower than every entry above, and the
		// narrowness is structural rather than incidental. Three constructs:
		// createReleaseCut, updateReleaseCutStatus and createAuditEvent. None
		// of them returns a row to a caller, so there is no directory-grade
		// PII here and nothing to enumerate -- the widest thing a leaked
		// context could do is append to an append-only release history that
		// an owner may already append to. The one READ it stamps
		// (Store.CutByVersion, over the owner-gated releaseCuts query) runs on
		// behalf of a caller the wall has already admitted as an owner, so the
		// stamp buys it nothing the caller did not already have.
		//
		// The stamp is applied INLINE in executeServerOnly, which returns a
		// RESULT and never a context -- so no later frame can inherit the mark
		// and open a different @serverOnly construct, which is the memql#2989
		// escalation. One seam, for the identity store's reason: a stamp
		// hand-rolled per call site is a stamp the next call site copies
		// slightly wrong, and this gate polices packages rather than sites.
		"integrations/release": "cutting a release of MemQL itself -- REQUEST-DERIVED, earned by every stamped path sitting downstream of the Go owner wall in the same function (asserted by integrations/release/owner_wall_test.go), and bounded to two append-only bookkeeping writes plus an audit event (epic memql#4434)",
		// The shopify CONNECTOR, and TWO shapes under one entry.
		//
		// SERVER-INITIATED: the mirror writes, whose @serverOnly mutations
		// exist because the concept is a mirror, stamped with the connector
		// actor that bounds the reach to that mirror alone (epic memql#4378);
		// and the connector's own bookkeeping under operatorContext.
		//
		// REQUEST-DERIVED, since Connect Shopify (design record
		// 2026-09-23-connect-shopify, 12.3, 12.5, 12.6): shopifyStoreAppSave
		// seals a person's pending app credentials, shopifyStorefrontTokenSet
		// seals a pasted Storefront token and re-points the store at it, and
		// the identity callback writes the store row -- each under
		// operatorContext, because a store row and its secrets are the
		// cluster's. What earns it is ORDER, and it is asserted rather than
		// stated: every such write is downstream of the store part
		// (@requiresCapability("execute", "app:deployables/store"), asked by
		// the engine at the builtin before the handler runs) and of
		// ResolveConnectSite's site checks in the same handler --
		// integrations/shopify/connect_precondition_test.go drives every
		// refusal and asserts no write is reached.
		//
		// REQUEST-DERIVED, since the store's verdict (design record
		// 2026-11-11-store-mirror-recording): the store's own acts --
		// shopifyStoreRetryDeliveries requeues its given-up deliveries,
		// shopifyStoreRegisterEvents records its subscription pass, and
		// shopifyStoreSetRecording pauses and resumes it and audits the
		// caller -- each under operatorContext, because the store row and the
		// inbound queue are the cluster's. Each is downstream of the same
		// store part and of the handler's caller check (the store's owner or
		// a cluster owner, storeForCaller), asked before anything but the
		// store row is read: integrations/shopify/verdict_test.go
		// (TestAStoreActIsRefusedForSomebodyWhoIsNeitherItsOwnerNorAClusterOwner)
		// and integrations/shopify/caller_gate_test.go
		// (TestSetRecordingIsForTheStoresOwnerOrAClusterOwner,
		// TestSetRecordingDeclaresTheStorePart) drive the refusals and assert
		// no write is reached.
		"integrations/shopify":           "the shopify CONNECTOR -- server-initiated mirror writes under the connector actor (epic memql#4378), plus REQUEST-DERIVED writes under operatorContext: Connect Shopify's, each downstream of the store part and the site checks (asserted by integrations/shopify/connect_precondition_test.go), and the store's own acts -- requeue, register again, pause and resume -- each downstream of the store part and the handler's caller check (asserted by integrations/shopify/verdict_test.go and integrations/shopify/caller_gate_test.go)",
		"component/inbound":              "the inbound webhook receiver -- REQUEST-DERIVED, earned in the same function: its ONE Execute (stageInboundRequest, @serverOnly since memql#5707) runs after the source allowlist and the HMAC check in ServeHTTP on a context carrying no caller identity, and the receiver's own tests assert that an unlisted source or a bad signature stages nothing",
		"integrations/email":             "the NDR mailbox reader -- server-initiated: the poller reads the bounce mailbox itself and stages each bounce through stageInboundRequest (@serverOnly since memql#5707); no request reaches its context. Plus one REQUEST-DERIVED stamp, earned by ORDER: the Integrations section's save writes a v1:platform:globalSecret row (cluster-owner tier) or a v1:platform:globalVariable row (written by a cluster owner or stamped server code) for an owner or a developer, so handleConfigure stamps a context it builds for the ONE row write it composed, whose name and id come from the manifest, after configureAuthorized has admitted the caller -- a refused role reaches no statement (TestConfigureIsOwnerOrDeveloperOnly), nothing else the handler sends carries the stamp (TestConfigureStampsInternalOriginOnItsRowWriteOnly), and against the real engine the developer's own calls are still refused (TestConfigureSavesAValueForEveryRoleTheSectionAdmits)",
		"component/outbound":             "the outbound delivery worker -- server-initiated: its one inline stamp is in stamp(), on the updateOutboundRequestStatus transitions it composes for rows it claimed, which a secret-target row refuses without it (memql#5480); the drain scan and the secret lookup run without it, asserted by component/outbound's TestOnlyTheWorkersStatusStampsCarryInternalOrigin",
		"component/identity/recoverykey": "break-glass recovery-key store -- REQUEST-DERIVED on the redeem path; earned by the argument being a digest of a presented secret rather than a caller-chosen id, asserted by component/identity/recoverykey/store_internal_origin_test.go",
		// REQUEST-DERIVED, and the SECOND exception -- not, as the first draft
		// of this entry said, "a credential store whose reads are
		// server-initiated by construction, same as the pat entry above". The
		// #3072 review caught that wording: ListForUser's only caller is a
		// request handler (handleRevokeWorkerToken, on s.stream.Context()), so
		// this is the shape memql#2989 refused and test/dslconformance/server_only_parsed_test.go
		// names as refuted. An allowlist entry whose stated reason is wrong is
		// worse than no entry -- the reason is what the next reader trusts, and
		// "server-initiated" invites a future caller to pass anything.
		//
		// Added when workerTokensForUser became @serverOnly (memql#3063): it
		// projects identityFull, so the row carries keyHash, registeredBy,
		// lastSeenAt and lastConnectedFromIP, behind a filter keyed on a
		// caller-supplied userId with no actor check.
		//
		// Two facts earn the exception, and both are ASSERTED, not merely
		// stated here:
		//   - the stamp lands on a context scoped to that one query, never the
		//     caller's, so it cannot open other @serverOnly constructs for the
		//     rest of the request (the memql#2989 escalation) --
		//     component/identity/workertoken/store_internal_origin_test.go;
		//   - every call site passes the AUTHENTICATED caller's subject rather
		//     than a request payload field. Without that, the exposure #3063
		//     closed reopens underneath the annotation with the annotation, the
		//     stamp test, and this gate all still green (measured during the
		//     #3072 review) -- component/grpc/worker_token_caller_scope_test.go,
		//     the analogue of the route_gate_test.go memql#2934 made
		//     component/identity/admin carry for exactly this reason.
		"component/identity/workertoken": "worker-token store -- REQUEST-DERIVED; precondition (userId is always the authenticated caller's subject) asserted by component/grpc/worker_token_caller_scope_test.go, memql#3063",
		// REQUEST-DERIVED, the recoverykey/workertoken shape: a package that
		// exists to hold ONE stamp, with nothing else in it. The @serverOnly
		// pair it satisfies (createUploadSession / completeUploadSession)
		// guards blobPath -- a storage path a caller must never author,
		// because a forged one points the complete step at another user's
		// bytes -- and the 'open' status stamp that stops a completed
		// session being re-driven. Three asserted facts earn the entry, all
		// in component/server/uploadsession/store_internal_origin_test.go:
		// the constructs really are @serverOnly in the loaded registry (the
		// stamp is required, not decorative); no Store method returns a
		// context (the memql#2989 escalation cannot happen); and the
		// rendered writes never name ownerUserId or status, while the READ
		// is deliberately unstamped so row admission stays the per-chunk
		// owner check.
		"component/server/uploadsession": "chunked-upload session store -- REQUEST-DERIVED; preconditions (stamp is required by @serverOnly, dies inside one call, and the writes never name an owner) asserted by component/server/uploadsession/store_internal_origin_test.go, memql#4782",
		// REQUEST-DERIVED, the uploadsession shape one concept along: a
		// package holding ONE stamp and nothing else. The @serverOnly pair
		// it satisfies (createLibraryFileVersion / supersedeLibraryFileHead)
		// guards blobUrl for the same reason -- a caller-authored storage
		// path would name another user's object, and GET
		// /artifacts/{id}/content?version={n} would stream it -- plus the
		// head's 'analyzing' status stamp, which is what stops a supersede
		// re-firing indexFileOnCreate and wiping the artifact's labels.
		// Asserted in component/server/fileversion/store_internal_origin_test.go:
		// the constructs really are @serverOnly in the loaded registry; no
		// Store method returns a context; and no rendered write names
		// ownerUserId. This package holds no reads AT ALL -- every version
		// read runs unstamped through component/server's own store, under
		// the caller's actor -- which is the strongest form of the third
		// property its sibling asserts.
		"component/server/fileversion": "library file-version supersede store -- REQUEST-DERIVED; preconditions (stamp is required by @serverOnly, dies inside one call, no write names an owner, and the package holds no reads) asserted by component/server/fileversion/store_internal_origin_test.go, memql#4806",
		// REQUEST-DERIVED, the fileversion shape one write earlier: the HEAD
		// row's create. createLibraryFile is @serverOnly because blobUrl is the
		// storage path every reader streams with the node's credential, and
		// while it was client-reachable a signed-in caller could point a row
		// they own at another user's object. Its server writers -- the upload
		// route, the chunked complete, skills capture, the app-session recorder
		// and the pipeline store -- all reach it through this package, which
		// holds nothing but the one stamp. Asserted in
		// component/server/libraryfile/store_internal_origin_test.go: the
		// construct is @serverOnly (and keeps ownerUserId and blobUrl
		// @createOnly) in the loaded registry; no Store method returns a
		// context; no write names ownerUserId or status; and -- the property
		// that keeps a forwarded caller value from riding the stamp -- a key
		// outside the actor's own library/{owner}/ prefix is refused before the
		// engine is reached.
		"component/server/libraryfile":      "library file create store -- REQUEST-DERIVED; preconditions (stamp is required by @serverOnly, dies inside one call, no write names an owner or status, and blobUrl must be under the actor's own library/{owner}/ prefix before the stamp is applied) asserted by component/server/libraryfile/store_internal_origin_test.go",
		"integrations/library/reviewstore":  "document feedback store -- REQUEST-DERIVED; library first admits the current artifact AND backing document under the original caller. Comment storage and version receipts borrow that verified document owner; one fixed artifact-scoped server-only approval read uses the system actor so collaborators cannot erase applied history. Revision and author are checked under the shared document lock. Cross-replica and access-denial tests in integrations/library/review_remove_test.go and review_replica_test.go",
		"integrations/library/versionstore": "document version store -- REQUEST-DERIVED; original caller ownership reads stay outside the package, the two writes are serverOnly and accept no owner; preconditions in integrations/library/versionstore/store_test.go",
		// File sharing (2026-11-18): v1:library:share and shareNotice are
		// @serverWritten, so their four writes need the stamp. Every decision
		// is made first in integrations/library/share.go under the original
		// caller: the sharer is a person who owns the file, the recipient is
		// one libraryShareDirectory offers them, the lifetime is one of four,
		// and a share being ended was read back as the caller's (internal
		// origin skips the write guard's owner check on an update).
		"integrations/library/sharestore": "file sharing store -- REQUEST-DERIVED; share.go decides each act under the original caller first (owns the file, recipient offered by the directory, one of four lifetimes, a share being ended read back as the caller's); only the four serverOnly sharing writes are admitted, none names an owner, the stamp dies in one Execute; preconditions in integrations/library/sharestore/store_test.go, acts across ranks in integrations/library/share_db_test.go",
		// THE AUDIT WRITERS (memql#5624). v1:identity:auditEvent is a
		// cluster-owner-tier concept, and its create now admits a cluster
		// owner or server code and nobody else. Each of these packages records
		// a decision its caller made -- training a file, publishing a site --
		// under that caller, who need be neither, so each stamps internal
		// origin on the ONE createAuditEvent it composes, inline as the
		// argument to that Execute. The statement is fixed and every value in
		// it quoted, so the mark reaches that construct and dies at the call.
		// Nothing else in either package is stamped.
		"integrations/library":  "the train audit event -- one inline stamp on the createAuditEvent auditTrain composes, the cluster-owner-tier create a person training their own file is otherwise refused (memql#5624)",
		"component/sitepublish": "the publish audit event -- one inline stamp on the createAuditEvent audit composes, the cluster-owner-tier create a person publishing their own site is otherwise refused (memql#5624)",
		// The first two are boot-time and server-initiated. The third,
		// readiness_write.go, is REQUEST-DERIVED on one path -- readinessRecompute
		// is reachable by a cluster owner -- and is earned by two preconditions
		// asserted in component/memql/readiness_internal_origin_test.go: the
		// stamped context REPLACES the caller's actor with a synthetic unranked
		// one, so no caller authority flows on; and every argument of the single
		// mutation it reaches is computed from the env manifest and the node's own
		// environment, so no caller-supplied value can reach a readiness row. A
		// caller may ask for a recompute and cannot influence what is recorded.
		//
		// The fourth, automation_graph_read.go, is REQUEST-DERIVED the same way:
		// the automationLoopStops builtin reads @serverOnly
		// workRunsStoppedByLoops for any caller holding read on
		// app:cluster/automations. It is earned by the same two preconditions,
		// asserted in component/memql/automation_graph_read_test.go
		// (TestTheLoopStopsReadAsTheClusterNotTheCaller,
		// TestTheStopsQueryIsServerOnlyAndTakesNoCallerArgument): the stamped
		// context REPLACES the caller's actor with a synthetic unranked cluster
		// owner, and the one query it reaches takes no argument. It is a READ,
		// and its reply is a projection that carries no run's payload.
		//
		// The fifth, module_registry.go's SetPackEnabled, is REQUEST-DERIVED
		// too: the Modules pack flip (Connect Shopify design, section 9). It
		// is earned by the adminops shape -- the one stamp sits downstream of
		// AuthorizeSetPackEnabled in the same function, whose refusal returns
		// before it, and is passed inline to the one Execute of
		// setPackEnabled. The caller's actor is KEPT, so provenance stays the
		// person; the stamp opens the clusterOwner tier's write guard for a
		// developer the gate already admitted onto a storefront pack, and
		// nothing else. Asserted in
		// component/memql/pack_flip_internal_origin_test.go (the stamp's
		// placement, and a refused caller never reaching the engine).
		//
		// The sixth, the authored bundle's lifecycle writes (memql#6022):
		// activateAuthoringBundle and setAuthoringBundleStatus became
		// @serverOnly, because every replica arms every bundle that reads
		// active. Their writers stamp inline at the one Execute each: the
		// gated activation's commit write (SetBundleActive -- REQUEST-DERIVED,
		// reached only through ActivateApprovedBundle, which refuses a bundle
		// that is not dryRunPassed or not the caller's, behind the callers'
		// own CanAuthor gates), the durable promote (downstream of the
		// owner-only promote gate) and the breaker's pause (server-initiated).
		// The write guard that holds the transition for raw writes is asserted
		// against a real database in
		// component/memql/authoring_bundle_activation_guard_db_test.go.
		//
		// The seventh, a bundle's member constructs (memql#6022, round 3):
		// createAuthoringConstruct became @serverOnly, and WriteAuthoredConstruct
		// is the engine's one writer of it, stamping inline at its one Execute.
		// The planner's capture and work compile -- integrations/planner may not
		// stamp, for the reason component/skills gives above -- hand the write
		// to it, and so does the durable promote. What bounds it is the
		// construct write guard: a construct joins only its own owner's bundle,
		// and only before that bundle has passed its dry run, so nothing written
		// through it reaches a bundle that is armed. Asserted against a real
		// database in component/memql/authoring_owned_rows_db_test.go.
		//
		// The eighth, a bundle coming to exist (memql#6022, round 4):
		// createAuthoringBundle became @serverOnly, because a rule's bundle id
		// is known before it is written and a bundle another person created
		// there first blocked its owner. WriteAuthoringBundle is the engine's
		// one creator of a draft bundle for the pipelines that may not stamp --
		// the planner's capture and work compile -- and the durable promote
		// writes through it too; it stamps inline at its one Execute, and every
		// caller mints the bundle's id fresh. Asserted against a real database
		// in component/memql/authoring_bundle_create_guard_db_test.go.
		//
		// The ninth, a bundle's Gate 1 verdict (memql#6022, round 5):
		// recordBundleValidation and recordBundleDryRun became @serverOnly,
		// because a verdict is the claim that a gate ran -- a work template runs
		// from a validated bundle, a bundle activates from dryRunPassed.
		// RecordBundleValidation is the engine's one recorder of Gate 1's
		// verdict for the planner's capture and work compile, each of which
		// runs the gate first; it stamps inline at its one Execute. The verdict
		// guard holds raw writes to the same rule; asserted against a real
		// database in component/memql/authoring_bundle_verdict_guard_db_test.go.
		//
		// The tenth, providerFederationSet's rows (provider_config_write.go):
		// REQUEST-DERIVED. A v1:platform:globalVariable row is written by a
		// cluster owner or by stamped server code
		// (platform_variable_write_guard.go), and the builtin admits a developer
		// as well as an owner. It is earned by ORDER and by what the caller
		// cannot choose: the stamp sits downstream of providersConfigAuthorized,
		// inline at the one Execute of each setGlobalVariable, and every row's
		// name and id come from federationFieldNames for a vendor of the closed
		// set. The caller's actor is KEPT, so provenance stays the person.
		// Asserted against a real database in
		// component/memql/provider_federation_set_db_test.go: both admitted
		// roles' saves land, a refused role reaches no write, and the
		// developer's own setGlobalVariable is still refused.
		"component/memql": "seed materialiser, authoring capability store (both boot-time), the module-readiness writer (epic memql#5077), the loop-stops reader (memql#5384), the sharing ledger's window read and the two machine acts (epic memql#5327 -- REQUEST-DERIVED, and each one stamps a LOCAL context for ONE rendered call after the caller's ownership of the machine has already been proven through the authorized workersForUser read; asserted by test/dslconformance's TestEveryGoCallerOfAServerOnlyConstructStampsInternalOrigin, which sees RenderCall since that epic), the machine energy-profile writer (REQUEST-DERIVED, one rendered owner-stamped write after private-authority/ownership checks, revision fencing and bounded research validation; fleet_energy_test.go and fleet_energy_db_test.go cover denial and persistence), the Modules pack flip (REQUEST-DERIVED, downstream of AuthorizeSetPackEnabled in SetPackEnabled; asserted by component/memql/pack_flip_internal_origin_test.go), the authored bundle's activation and breaker-pause writes (memql#6022 -- the gated activation's commit write is REQUEST-DERIVED, behind ActivateApprovedBundle's dryRunPassed and owner checks), and the one writer of a bundle's member constructs (WriteAuthoredConstruct, memql#6022 -- held by the construct write guard to the owner's own bundle before its dry run), and the one creator of a draft bundle and recorder of its Gate 1 verdict for the pipelines that may not stamp (WriteAuthoringBundle, RecordBundleValidation, memql#6022 -- every caller mints the id fresh and runs the gate first), and providerFederationSet's variable rows (REQUEST-DERIVED, downstream of providersConfigAuthorized, row names and ids from federationFieldNames; component/memql/provider_federation_set_db_test.go)",
		// SERVER-INITIATED, not request-derived -- the same class as
		// integrations/agent/worker below rather than the three exceptions
		// above, and the distinction is worth stating because this package
		// sits next to a wire surface.
		//
		// The three app-session mutations are @serverOnly (memql#4360), and
		// OriginClient is the zero value, so without the stamp every session
		// row write is refused with only a WARN -- sessions that never appear,
		// evidence at a log level nobody watches.
		//
		// What makes it server-initiated: nothing here takes a caller-supplied
		// identifier off a wire request. The session id is engine-minted, the
		// worker id is resolved from the registry by the engine's own
		// selection, the transcript is chunk data arriving on a stream the
		// COCKPIT opened outward, and ownerUserId comes from the planner's
		// resolution of the Task's owner. WorkerService's own request path
		// (component/worker/server.go) stamps nothing and must not: it is on
		// the wire-path deny list below, and the registration writes it makes
		// go through mutations that are not @serverOnly.
		//
		// The stamp is scoped to ONE Execute call and cannot escape --
		// appSessionWriteContext's result is a local in each store method and
		// is never returned, so no later frame inherits the mark. That is the
		// memql#2989 escalation shape, and it is asserted rather than asserted
		// here: component/worker/appsession_store_test.go.
		"component/worker": "app-session row writes -- server-initiated; the ids are engine-minted and the payload arrives on a stream the cockpit opened, with no caller-supplied identifier in scope (memql#4360)",
		// SERVER-INITIATED (epic memql#4794). The packages pipeline advances
		// a deployment by writing its own row, six times, across stage
		// handoffs that frequently land on a different node from the one the
		// person clicked on -- so on the write path there is no caller in
		// scope at all, and actor.userId is empty. Every one of those
		// mutations is @serverOnly and OriginClient is the zero value, so
		// without the stamp each advance is refused with only a WARN: a
		// deploy that appears to hang with nothing in the timeline.
		//
		// What makes it server-initiated rather than request-derived: no
		// caller-supplied identifier is in scope on any write. The deployment
		// id is engine-minted, ownerUserId is COPIED off the package row the
		// starting caller already read under their OWN actor (so it cannot
		// name a user that caller could not act as), and the report is the
		// output of the offline analysis rather than anything a caller sent.
		//
		// The update feeds write through the same stamp, and the webhook feed
		// was the one entry point that held a caller's text:
		// packageNoteUpstreamFromWebhook is a builtin, which any signed-in
		// client's query can name (@sdk has no engine effect), and it noted
		// whatever source and body it was handed -- a forged push that moved
		// every tracking package's cue and started an armed source's automatic
		// deploy. It now refuses every call that did not arrive with internal
		// origin before its first read, and takes no delivery from its caller
		// at all: it is handed the staged inboundRequest's id and reads the
		// source, the body and the receiver's signatureVerified from the row,
		// noting nothing from an unverified one
		// (component/packages/feeds_test.go). The one caller-supplied value
		// left is that row id, and all it can name is a delivery the inbound
		// receiver verified.
		//
		// The stamp is scoped to ONE Execute call and cannot escape: it is
		// applied inline inside store.writeInternal and the marked context is
		// never returned, so no later frame inherits it -- the memql#2879
		// shape. Reads are deliberately UNSTAMPED and run under the caller's
		// own actor, which is what keeps row admission the composite tier's
		// decision. Both asserted in
		// component/packages/internal_origin_test.go.
		"component/packages": "package deploy pipeline -- server-initiated; stage advances happen after cross-node handoffs with no caller in scope, every id is engine-minted, and the webhook feed refuses every call without internal origin and reads its delivery from the staged row (memql#4794, epic memql#5477)",
		// PIPELINES (epic memql#5477). SERVER-INITIATED, and the argument is
		// component/packages' one step on, because a pipeline hangs off a
		// package and borrows its owner.
		//
		// Most of its work is the runner's: a GitHub delivery staged on the
		// inbound seam, the every-minute poll, and the agent driver that
		// claims and concludes runs on another replica (Task 10b). There the
		// stamp opens the @serverOnly constructs the work is made of -- the
		// cross-owner reads (a delivery must find every owner's pipeline of a
		// repository; recovery must find a run whose driver died) under the
		// package's OWN synthetic system actor, and the four writes under the
		// row owner's borrowed authority, which the mutations stamp
		// ownerUserId from. Without it every run would be refused with one
		// WARN and the check run would sit queued forever.
		//
		// "The runner's" is ENFORCED, not assumed. The driver is subscribed to
		// run events on agent nodes and no request reaches it. The delivery
		// and the poll ARE reachable: pipelinesTrigger and pipelinesPoll are
		// builtins, which any signed-in client's query can name (@sdk has no
		// engine effect; an earlier version of this argument said they had
		// "no caller", and a review proved otherwise). So both refuse every
		// call that did not arrive with internal origin, before their first
		// read -- the automation executor stamps it on a tree-loaded
		// automation's step context and on nothing a client sends -- and the
		// trigger takes no delivery from its caller at all: it is handed the
		// staged row's id and reads the body, the headers and the
		// receiver's signature verdict from the row, refusing anything but a
		// verified github row. The one caller-supplied value that reaches a
		// stamped call there is that row id, and all it can name is a delivery
		// GitHub signed.
		//
		// What a PERSON reaches -- connect, disconnect, re-run, cancel -- is
		// downstream of an owner-scoped read under their own actor
		// (packageById under the composite tier plus an explicit owner match;
		// pipelineForOwner; pipelineRunForOwner), so no caller-supplied
		// identifier reaches a stamped call until the caller has been shown
		// to own the row it names, and the owner borrowed is COPIED off that
		// row, never taken from an argument. Every other id is derived
		// (sha256 of the package id or the run key) or GitHub's.
		//
		// ONE EXCEPTION, and it is bounded: a cluster owner may disconnect
		// ANY pipeline, so an operator can free a repository a departed
		// owner's pipeline holds (connect refuses every other source while it
		// is active). When their own owner-scoped read comes back empty and
		// their OWN verified role is the cluster owner's -- never a synthetic
		// actor's, which is refused as no person before any read -- the
		// pipeline is read server-side (pipelineById). That widens nothing a
		// cluster owner does not already read through the composite tier, and
		// the write it reaches is the status alone, under the row owner's
		// borrowed authority, owner copied off the row.
		//
		// The stamp is applied in ONE place, inline as the argument to
		// dslStore.executeInternal's single Execute, and the marked context is
		// never returned. Asserted, with the person-facing precondition and
		// the runner capabilities' origin refusal, in
		// component/pipelinerun/internal_origin_test.go.
		"component/pipelinerun": "pipelines -- server-initiated; the trigger and the poll refuse every call without internal origin and the trigger reads its delivery from the staged row, the driver has no caller, and every person-facing act is downstream of an owner-scoped read under the person's own actor, save a cluster owner's disconnect (epic memql#5477)",
		// THE PIPELINES EXECUTOR's fleet half (epic memql#5478, #5494).
		// SERVER-INITIATED: its one caller is the pipelines driver on an agent
		// node (component/pipelinerun, the entry above), which claims and
		// drives runs on goroutines of its own; no request is in scope by the
		// time a step reaches the executor.
		//
		// What the stamp opens is not a construct but the dispatcher's
		// PIPELINE PURPOSE (integrations/agent/worker/pipeline_purpose.go,
		// rule 1). The purpose switches the agent gates off -- there is no
		// agent -- so only the engine's own Go may claim it, and the dispatcher
		// reads exactly this stamp to know it is. What it stands on instead
		// are two consents and a switch, none of them the stamp's to give: the
		// pipeline owner's (compute: cluster_and_fleet, checked by the seam
		// before a step is handed over), the machine owner's (pipelines=allowed,
		// required by the gate and re-read on the replica that dispatches), and
		// the owner's computer-use off switch, which still refuses.
		//
		// No caller-supplied identifier is in scope: the owner whose machines
		// are routed over and whose authority is bound is copied by the driver
		// off the pipeline row, and the run and step are the driver's own.
		//
		// A retry names machines, and that is not a caller-supplied identifier
		// either. worker.Request.PinRegistration and ExcludeRegistrations
		// (filled in dispatchStep from the attempt's placement) are registration
		// ids that EARLIER ATTEMPTS OF THE SAME STEP reported back as
		// worker.Result.WorkerId. The engine's own driver
		// (component/pipelinerun) reads them off its journal and chooses which to
		// pin or exclude; nothing a caller, a request or a model sends is ever
		// one of them. They only NARROW the machines the owner's own routing and
		// consents already offered and admit none, and the dispatcher refuses
		// either field on every purpose but the pipeline's
		// (integrations/agent/worker/pipeline_purpose.go, machineNarrowingBinding),
		// which is itself admitted only under this stamp. Asserted in
		// integrations/pipelinesteps/fleet_attempt_test.go
		// (TestPlacementPinsAndExcludesThroughTheDispatcher).
		//
		// The stamp is applied in ONE place, inline as the argument to the one
		// Dispatch call in fleet.go, on a context made for that call and never
		// returned -- asserted by integrations/pipelinesteps/internal_origin_test.go.
		"integrations/pipelinesteps": "the pipelines executor's fleet half -- server-initiated, its one caller the agent's pipelines driver; the stamp is how the dispatcher admits the pipeline purpose from the engine's own Go and nothing else, applied inline on the one Dispatch call; a retry's pin and exclusions are registration ids earlier attempts of the same step reported, chosen by the driver and never by a caller (epic memql#5478)",
		"integrations/agent/worker":  "worker store, server-initiated",
		// Owned-work turn preparation issues exactly two fixed native Training
		// reads. Both revalidate the run/goal/source under the unchanged actor;
		// neither accepts caller-supplied owner or run identifiers. Inline stamps
		// die at those reads, never reaching authored calls, the model or tools.
		// work_training_origin_test.go bounds the sites and work_training_test.go
		// verifies client origin on every other preparation call. The real app
		// Teach/turn hop test also refuses direct client calls to either reader.
		"integrations/agent": "owned-work Training preparation only: two fixed native read calls, unchanged actor and fresh source authorization; no internal origin escapes to model/tool execution",
		// THE WORK SPINE's entry points (epic memql#4966). SERVER-INITIATED,
		// and not one of the request-derived exceptions -- stated rather than
		// borrowed, because the createGoal and decideApproval paths DO begin at
		// a person, which is the shape call_origin.go warns about.
		//
		// What makes it server-initiated is that NO CALLER-SUPPLIED IDENTIFIER
		// IS IN SCOPE ON ANY STAMPED CALL. Every id the stamp reaches is
		// engine-minted (core/id, in this package) or copied off a row the
		// caller ALREADY READ UNDER THEIR OWN ACTOR -- a goal through
		// workGoalForOwner, a run through workRunForOwner, an approval through
		// the caller's own pending list. A caller who cannot read the row
		// cannot reach the write, and the owner value can therefore never name
		// a user the caller could not act as. The two sweeps have no caller at
		// all: they are a scheduled automation on the cron leader.
		//
		// The stamp is not a widening. All nine work mutations are @serverOnly
		// (dsl/work/mutations.memql), OriginClient is the zero value, and the
		// function validator refuses an unstamped @serverOnly write with only a
		// WARN -- so without it createGoal returns ids nothing stored, a decided
		// approval never reaches the run parked on it, and the sweeps close
		// nothing. That is the shape of bug that survives a release, which is
		// why this package stamps rather than being exempted from the
		// annotation.
		//
		// WHAT IT DOES NOT BUY, and this is the narrowing worth stating: the
		// READ gate has no internal-origin bypass, so the stamp cannot widen a
		// read by one row. Every owned read here runs UNSTAMPED under the
		// caller's own actor, and every owned WRITE runs under the row owner's
		// borrowed authority -- because the write guard ignores the clusterOwner
		// arm (memql#4312), so internal origin is what opens the CONSTRUCT and
		// the borrowed actor is what makes the row writable.
		//
		// The stamp is applied INLINE inside store.executeInternal and the
		// marked context is never returned, so no later frame can inherit it and
		// open a different @serverOnly construct -- the memql#2989 escalation.
		// Asserted rather than asserted here:
		// integrations/work/internal_origin_test.go drives every capability
		// with a client-origin context against a recording executor, and counts
		// the stamp sites.
		"integrations/work":      "the work spine's entry points -- server-initiated; every id is engine-minted or copied off a row the caller already read under their own actor, and its nine @serverOnly writers are refused without it (epic memql#4966)",
		"integrations/procedure": "procedure learning's two entry points (epic memql#5402) -- server-initiated, triggered by a run finishing or by a schedule; every id is engine-minted or copied off a row it read under the OWNER's actor, and the authoring mutations it writes (createAuthoringBundle, createAuthoringConstruct, recordBundleValidation, recordConstructGoalSignature) are refused without it",
		// The Materializer (epic memql#4977). The context here IS derived
		// from an inbound capability call, so the gate's own warning is the
		// right question to ask -- and the answer is that the stamp opens a
		// construct and changes NOTHING about who is writing.
		//
		// THE ACTOR IS NEVER TOUCHED. `integrations/compose` has no
		// `ContextWithUserActor` at all: unlike campaigns' drain worker and
		// component/worker's store, it borrows nobody's authority, because
		// everything it writes is the caller's own. So the composite owner
		// tier still decides every row, the caller can only ever write
		// compositions they own, and what the stamp buys is exactly its
		// @serverOnly writers -- the composition ones, @serverOnly because
		// `provenanceEmbedded` and `modelsUsed` ARE the provenance, and a
		// record a caller can author says nothing; and createLibraryFile for
		// the output, @serverOnly because blobUrl is a storage path the node's
		// credential reads back, which store.createLibraryFile holds to the
		// caller's own library/{owner}/ prefix before the stamp.
		//
		// Every id it writes is engine-minted (`id.NewShortId`) or copied
		// off a row the caller already read under their own actor: the
		// recipe id passed to recordComposeRecipeRun is only used after
		// `recipeById` returned a row for it, unstamped, under the caller.
		//
		// The stamp is applied INLINE inside store.executeInternal and the
		// marked context is never returned, so no later frame can inherit
		// it and open a different @serverOnly construct -- the memql#2989
		// escalation. Asserted rather than asserted here:
		// integrations/compose/capabilities_test.go's
		// TestTheStampNeverEscapesItsCall counts the site with comments
		// stripped.
		"integrations/compose": "the Materializer's writers -- the stamp opens its @serverOnly mutations (the composition writers, and createLibraryFile once its key is held to the caller's own library/{owner}/ prefix) and changes no actor, so the composite owner tier still decides every row and a caller can only ever write their own (epic memql#4977)",

		// The knowledge seeder's freshness stamp. stampDomainSeeded executes ONE
		// fixed statement -- markKnowledgeDomainSeeded with a quoted domain id --
		// INLINE on the marked context and never returns it, so no later frame
		// inherits the stamp. It changes no actor and writes only lastSeededAt
		// and staleSignalCount on an EXISTING catalog row (the update contract
		// refuses a missing one). Its context can be request-derived: any
		// signed-in caller may ask for seedDomainContent, which ends in this
		// stamp. That is why the exception is bounded to the one site below,
		// and why it grants nothing: the stamp records a seed or refresh its
		// caller already caused. @serverOnly exists only so no client calls the
		// stamp free-standing on a public-tier catalog row
		// (integrations/knowledge/domain_stamp_db_test.go).
		"integrations/knowledge": "the knowledge seeder's freshness stamp -- one fixed markKnowledgeDomainSeeded statement executed inline on a context that is never returned; it changes no actor and only records, on an existing catalog row, a seed or refresh its caller already ran",
	}

	// The wire path. These must never appear, allowlist or not: every handler
	// under them runs on a context derived from an inbound request, which is
	// precisely the case call_origin.go forbids. Listed explicitly so the
	// failure names the rule rather than just "not in the allowlist".
	wirePath := []string{"component/grpc", "component/node"}

	seen := authReferences(t, "ContextWithInternalOrigin")

	if len(seen) == 0 {
		t.Fatal("no ContextWithInternalOrigin calls found anywhere -- this gate has stopped resolving them and would now pass vacuously")
	}
	// This request-derived exception admits one reviewed native host, not every
	// future caller in the installation package. A second stamp or another file
	// must undergo a new boundary review even though the package is listed.
	selectionStamps := seen["integrations/installation"]
	if len(selectionStamps) != 1 || !strings.HasPrefix(selectionStamps[0], "integrations/installation/selection.go:") {
		t.Errorf("installation internal admission must remain the single selection.go stamp: %v", selectionStamps)
	}
	// The knowledge exception is the same shape: one reviewed inline stamp in
	// stampDomainSeeded. A second stamp in the package needs its own review.
	knowledgeStamps := seen["integrations/knowledge"]
	if len(knowledgeStamps) != 1 || !strings.HasPrefix(knowledgeStamps[0], "integrations/knowledge/seed_domain_content.go:") {
		t.Errorf("the knowledge exception admits only stampDomainSeeded's single inline stamp in seed_domain_content.go: %v", knowledgeStamps)
	}

	for _, dir := range sortedKeys(seen) {
		for _, banned := range wirePath {
			if dir == banned || strings.HasPrefix(dir, banned+"/") {
				t.Errorf("%s stamps internal origin:\n  %s\nEvery handler here runs on a context derived from an inbound request. "+
					"component/auth/call_origin.go forbids that outright, and internal origin is the only thing that opens the "+
					"@serverOnly gate -- so this would expose directory-grade PII for any user the caller names.",
					dir, strings.Join(seen[dir], "\n  "))
			}
		}
		if _, ok := allowed[dir]; !ok {
			t.Errorf("%s stamps internal origin but is not in the allowlist:\n  %s\nIf that is deliberate, add it with the reason it does server-initiated work. "+
				"If the context it stamps is derived from an inbound request, it is a security defect, not an allowlist gap.",
				dir, strings.Join(seen[dir], "\n  "))
		}
	}

	// A stale entry is a gate that has quietly stopped covering anything.
	for _, dir := range sortedKeys(allowed) {
		if _, ok := seen[dir]; !ok {
			t.Errorf("stale allowlist entry %q -- it no longer stamps internal origin, so remove it. "+
				"Entries that cover nothing make the list look more considered than it is.", dir)
		}
	}
}

// authReferences is every REFERENCE to component/auth's `symbol` in a
// git-tracked non-test .go file, by directory: "file:line" per reference. It is
// the walk TestOnlyAllowlistedPackagesStampInternalOrigin was written with, and
// the pack-caller gate shares it (pack_caller_conformance_test.go).
func authReferences(t *testing.T, symbol string) map[string][]string {
	t.Helper()
	out, err := exec.Command("git", "ls-files", "-z", "*.go").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}

	fset := token.NewFileSet()
	seen := map[string][]string{} // dir -> "file:line"

	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" || strings.HasSuffix(rel, "_test.go") {
			// Test files are excluded deliberately: call_origin_test.go must
			// construct an internally-stamped context to test the override,
			// and a gate that forbade that would forbid testing the thing it
			// polices.
			continue
		}
		file, perr := parser.ParseFile(fset, rel, nil, 0)
		if perr != nil {
			continue // not buildable on its own (build tags etc.); not this gate's business
		}

		// Resolve however THIS file refers to component/auth.
		local := map[string]bool{}
		for _, imp := range file.Imports {
			path, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil || path != "github.com/znasllc-io/memql/component/auth" {
				continue
			}
			switch {
			case imp.Name == nil:
				local["auth"] = true
			case imp.Name.Name == ".":
				local[""] = true // dot-import: the call is unqualified
			default:
				local[imp.Name.Name] = true
			}
		}
		// Inside component/auth itself the call is unqualified.
		if file.Name.Name == "auth" && strings.HasPrefix(rel, "component/auth/") {
			local[""] = true
		}
		if len(local) == 0 {
			continue
		}

		// Match any REFERENCE to the symbol, not only a call in Fun position.
		//
		// Matching calls was the obvious implementation and it was trivially
		// defeatable: `f := auth.ContextWithInternalOrigin` and then `f(ctx)`
		// is not a CallExpr naming the symbol, so four separate bypass forms
		// placed in component/grpc produced no output at all from this gate.
		// A gate on a security invariant that a function value walks past is
		// not a gate.
		//
		// The anti-grep rationale survives intact: comments and string
		// literals are neither SelectorExpr nor Ident, so the three prose
		// cases in the header are still not matched. The one thing that must
		// be skipped is the declaration itself, or component/auth reports its
		// own definition.
		// The declaring identifier, by POINTER identity.
		//
		// The obvious spelling -- returning true from ast.Inspect on the
		// FuncDecl -- is a no-op: true means "descend into children", and
		// FuncDecl.Name is a child, so the declaration matched anyway. That
		// was not cosmetic. It made component/auth permanently present in
		// `seen`, so the stale-allowlist check below could never fire for it
		// (verified: deleting component/auth's only real use still passed),
		// and it propped up the len(seen)==0 vacuity guard with a match that
		// exists as long as the function does.
		//
		// Returning false would skip the declaration AND its body, which is
		// wrong in general -- a function may legitimately reference the symbol
		// inside itself.
		declIdent := map[*ast.Ident]bool{}
		for _, d := range file.Decls {
			if fn, isFunc := d.(*ast.FuncDecl); isFunc && fn.Name.Name == symbol {
				declIdent[fn.Name] = true
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			var (
				matched bool
				pos     token.Pos
			)
			switch ref := n.(type) {
			case *ast.SelectorExpr:
				pkg, isIdent := ref.X.(*ast.Ident)
				matched = isIdent && local[pkg.Name] && ref.Sel.Name == symbol
				pos = ref.Pos()
				if matched {
					// Stop descending. Sel is an *ast.Ident with the same
					// name, so in a file that ALSO dot-imports component/auth
					// (making local[""] true) the Ident arm below would record
					// the same reference a second time. Not reachable on this
					// tree -- no file both aliases and dot-imports -- but the
					// double-count is silent, and a doubled position list
					// reads as two violations where there is one. Credit
					// PR #2933, which guarded this from the start.
					dir := filepath.Dir(rel)
					seen[dir] = append(seen[dir], fset.Position(pos).String())
					return false
				}
			case *ast.Ident:
				matched = local[""] && ref.Name == symbol && !declIdent[ref]
				pos = ref.Pos()
			}
			if matched {
				dir := filepath.Dir(rel)
				seen[dir] = append(seen[dir], fset.Position(pos).String())
			}
			return true
		})
	}

	return seen
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
