package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Static guard: every embedded file is still embedded
// (znasllc-io/memql#3165).
//
// # The defect this exists to catch
//
// `//go:embed` resolves against the MODULE, not the filesystem. A `go.mod`
// appearing in a SUBDIRECTORY of an embedded tree removes everything beneath
// it from the embed -- silently. Not a warning, not a non-zero exit, not a
// line of output. `go build` succeeds, the binary ships, and the missing files
// surface at runtime as a namespace that will not load or a migration that
// does not exist.
//
// Only a `go.mod` sitting AT the directory the pattern names errors out
// ("cannot embed directory X: in different module"). One level down and it is
// silent. Measured in a scratch module on 2026-08-06:
//
//	tree/{a.txt, sub/b.txt, sub/c.txt}, //go:embed all:tree
//	  no nested go.mod       -> EmbedFiles = 3, go build exit 0
//	  tree/sub/go.mod        -> EmbedFiles = 1, go build exit 0   <-- silent
//	  tree/go.mod            -> go list exit 1, go build exit 1   <-- loud
//
// # Why that is the exact hazard of memql#3165
//
// #3165 draws `go.mod` boundaries inside this repo. Two embedded trees sit
// directly in the blast radius:
//
//   - dsl/ -- 217 files across 32 `all:<domain>` patterns in dsl/embed.go.
//     The whole DSL corpus the engine loads at boot.
//   - component/database/ -- 28 `memory-nodes/migrations/*.sql` files. The
//     schema migrations that run on startup.
//
// A module boundary placed at `dsl/cognition/` or
// `component/database/memory-nodes/` -- both plausible splits -- empties part
// of the corpus with a green build.
//
// # Why the existing tests do not catch it
//
// test/dslconformance/embed_test.go asserts namespace REACHABILITY: it walks the embedded FS
// and checks the domains it finds parse and resolve. A domain that vanished
// entirely is simply not walked, so a subset of a corpus looks exactly like a
// smaller corpus. Nothing in the tree asserts HOW MANY files are embedded, so
// nothing notices a drop. This guard is the only detector.
//
// # WHY IT LIVES IN THE ROOT PACKAGE
//
// Because this gate reads a SET a subprocess returned, and Go's test cache
// cannot key on that. The cache records the files a test OPENS; it has no way
// to record the 183-package answer `go list` gave. So in any cacheable
// package this test reports a stale green over an inventory it never looked
// at -- the memql#2972 fail-open, reopened by caching, which is precisely the
// reasoning memql#3162 recorded when it kept the root package on `-count=1`.
//
// Verified rather than assumed, on 2026-08-06: `go test ./scripts/ci/` twice
// in a row prints `(cached)` on the second run. ci.yml's go-tests lane runs
// scripts/ci through the cacheable complement and runs the root package in its
// own deliberately-uncached `-count=1` step. The seven existing `git ls-files`
// sweeps live here for the same reason. So does this one.
//
// The root package is also reached by the go-checks gate-inputs step (`./`),
// so the guard still runs on a docs-only or scripts-only PR where RUN_GO is
// false.

// embedInventory pins the number of files each package embeds.
//
// Measured on 2026-08-06 at 714ccbb4 via
// `go list -json github.com/znasllc-io/memql/... | jq -r 'select(.EmbedFiles) |
// "\(.ImportPath) \(.EmbedFiles|length)"'`: 11 packages, 270 files.
//
// The map is EXACT in both directions on purpose. A package that stops
// embedding, embeds fewer files, or starts embedding without being listed is
// all the same event -- somebody changed what ships inside the binary -- and
// each should be an explicit edit here rather than a silent drift.
var embedInventory = map[string]int{
	"github.com/znasllc-io/memql/cockpit/internal/desktopmenu":      1,  // Embedded icon; measured after Cockpit consolidation.
	"github.com/znasllc-io/memql/cockpit/internal/worker/workbench": 1,  // Embedded workbench launcher; measured after consolidation.
	"github.com/znasllc-io/memql/component/calls":                   1,  // reaction_identifiers.json: exact public/native relay catalog, measured with go list.
	"github.com/znasllc-io/memql/component/compose":                 14, // Actual renderer sources + pinned module files + license for reproducible source ZIPs.
	"github.com/znasllc-io/memql/component/compose/emaildoc":        24, // the built-in email layouts: the four of #6032 plus twenty more for email composition (2026-11-05), measured by the gate
	"github.com/znasllc-io/memql/core/costestimate":                 1,  // prices.json: measured API-equivalent price evidence.
	"github.com/znasllc-io/memql/core/num":                          1,  // Actual numeric conversion source used by the packaged renderer.
	"github.com/znasllc-io/memql/component/memql":                   1,  // os_navigation.json: generated OS navigation contract
	"github.com/znasllc-io/memql/component/recoverybundle":          1,  // checklist.md.tmpl, the restore checklist `recovery-bundle open` writes as RESTORE.md; measured with go list (2026-11-26)
	"github.com/znasllc-io/memql/component/edge":                    3,  // site_refresh.js, view.js and the sandbox-only reviewer overlay
	"github.com/znasllc-io/memql":                                   1,  // VERSION
	"github.com/znasllc-io/memql/component/architecture/embedded":   1,  // platform.graph.json only; source topology is generated, not embedded.
	// Installation owner landing adds one migration pair; 152 files measured with go list (2026-11-06).
	// Release profile and build-intent migration pairs: 144 files measured by the CI inventory gate on 2026-10-24.
	// +4: private room-code lookup and camera-viewing clock migration pairs, measured by this gate (2026-12-02).
	// +2: the session-account migration pair (20261201100000), carried through the merge with main (account switching, Task 1.1).
	// +2: the run destination lookup key migration pair (20261208120000), main's stable lookup key 34; capacity's worker credential moves to 35.
	"github.com/znasllc-io/memql/component/database":    260, // 254 (claude/capacity) + 2 (main) when the capacity branch merged main a second time; measured with the inventory gate after the merge (2026-12-06). +2: the deployable stage investigations migration pair (20261205010000), the standing rules and investigations of a pipeline stage kept apart for each installed deployable's Work destination; measured with go list (2026-12-05). +2: the calls worker credential lookup migration pair (20261206020000), which landed with capacity Task E10 without this count; measured with go list (2026-12-06). +2: the calls capacity notice pending column migration pair (20261206040000), a reserved place with no outcome yet (capacity Task E11 fix round 3), counted from the migrations directory (2026-12-06). +2: the calls capacity notices migration pair (20261206030000), the notice log and the claim per kind (capacity Task E11), counted from the migrations directory (2026-12-06). +2: the calls processing room leases migration pair (20261206010000), the talk load each speech manager's live leases carry (capacity Task E9), counted from the migrations directory (2026-12-06). +2: the calls capacity ledger migration pair (calls_capacity_holds, calls_capacity_events, calls_processing_workers), measured with go list after merging main (2026-12-06). Measured with go list after the daily directory, proposal and interaction migrations. +12: goal approvals, goal plans, machine claims, Contour scenes, pipeline investigations and preferred scene selection each add a migration pair. +2: the required accounts migration pair (20261129070000), the day-one list of the people in no account and its record (client approval steps 2 to 4, Task E4), counted from the migrations directory (2026-11-29). +2: the account notice migration pair (20261129060000), the account notices outbox and the two delivery columns it adds to the client boundary pass's notices; counted from the migrations directory (2026-11-29). +2: the client boundary pass migration pair (20261129050000; renamed from 20261129040000 when main's lookup table pair took that version, because bun refuses two migrations with one version at boot), the one-time pass's completion record and its notices (2026-11-29). +2: the lookup table migration pair (20261129040000), measured with go list (2026-11-29). +2: the latest-node reader's id-first key read migration pair (20261129030000), measured with go list (2026-11-29). +2: the pipeline scope fence lookup index migration pair (20261129020000); count copied from the gate's own failure message (2026-11-29). +2: the Callkey platform links migration pair (20261128050000), which landed without this count; measured with go list (2026-11-28). +2: store sales facts migration pair (20261112110100), combined with account export; measured with go list after consolidation (2026-11-12). +2: the account export migration pair (20261112130000): the export's record, moved rows and change records; count copied from the gate's own failure message (2026-11-12). +2: the account ownership migration pair (20261112100000), measured with go list (2026-11-12). +2: the installation restore lifecycle migration pair (20261109200000), counted from the migrations directory (2026-11-09). +2: the installation revision close migration pair (20261109150000), measured with go list (2026-11-09). +4: the statistics scale review's migration pairs, the email walk's recovery columns (20261109090000) and the website rollup's incremental state (20261109090100), measured with go list (2026-11-09). 154 + 12 (main) + 12 (website and email statistics), merged 2026-11-08; verify with the gate. +2: email statistics walk start migration pair (20261108090400), measured with go list. +2: email statistics facts and watermark migration pair (20261108090300), measured with go list. +2: edge statistics day finalization migration pair (20261108090250), measured with go list. +2: edge statistics rollup tables migration pair (20261108090200), measured with go list. +2: edge request visit fields migration pair (20261108090100), measured with go list. +2: edge visitor secret and country database migration pair (20261108090000), measured with go list. +2: release archive supersession basis migration pair (20261108210000), measured by the inventory gate after merging main (2026-11-08). +2: pipeline run lease observation migration pair (20261108190000), measured with go list (2026-11-08). +2: retained Application history cursor migration pair, measured with go list (2026-11-08). +2: role-test session account migration pair (20261108120000), and +4: legacy pipeline log enrollment list and its fence admission migration pairs (20261108150000, 20261108150100); 160 measured with go list after merging main (2026-11-08). +2: role-test custom and organization roles migration pair (20261107010000); 154 measured with go list after merging main (2026-11-08). +2: closed-chunk compaction progress migration pair (2026-11-06). +2: worker registration observation-list migration pair, measured with go list (2026-11-06). +2: release draft upload lease migration pair, count copied from the gate's failure message (2026-11-01). +2: owner-enrolled published input schedule migration pair, measured with go list (2026-10-20). +2: published candidate archival migration pair, measured with go list (2026-10-20). +4: pipeline Library fence and fair artifact retention queue migration pairs, measured with go list (2026-10-20). +2: release candidate succession migration pair, measured with go list (2026-10-19). +2: SARIF publication journal pair, measured with go list (2026-10-16). +2: Fleet capability retirement migration pair, measured with go list (2026-10-14). +2: reconciliation observation migrations, measured with go list (2026-10-13). +2: liveness storage migration pair, measured with go list (2026-10-13). +2: concept retention progress migration pair, measured with go list (2026-10-13). +2: shared row schema migration pair, measured with go list (2026-10-13). +2: retention checkpoint migration pair, measured by the inventory gate (2026-10-13). +2: installation rollback journal migration pair, measured with go list. +2: started preparation retirement migration pair, measured with go list.  +2: permanent producer-scope fence migration pair, measured with go list.  +2: atomic preparation promotion migration pair, measured with go list. +2: installation preparation journal migration pair, measured with go list. +2: installation revision journal migration pair, measured with go list after merging current main. +2: publication catalog evidence pair, measured with go list. +2: release draft effect-fence migration pair, measured with go list.  +2: immutable release candidate approval/publication journal migration pair, measured with go list. +2: artifact reference and retirement fence migration pair, measured with go list. +2: durable pipeline artifact upload journal migration pair, measured by the gate. +2: automation claim expiry migration pair, measured by the gate. +2: shared access-request notice migration pair, measured with go list after merging main. -2: the moduleReadiness history-collapse pair LEFT the embed (memql#5604) -- it is a Go migration now, 20260921000000_module_readiness_history_collapse.go under the same version, because its one DELETE outlived pgdriver's 10 s read deadline on a production instance and a .sql file can only ever be one statement per loop; the Go form deletes in bounded, committed batches and resumes from a cursor. Count copied from the gate's own failure message, never derived. +2: current work-run head projection migration pair, measured with go list on 2026-09-26. +2: organization child-attribution migration pair, measured with go list. +2: resumable bootstrap enrollment migration pair, measured with go list. +2: the moduleReadiness history-collapse pair (epic memql#5316, issue memql#5325) -- v1:platform:moduleReadiness had no retention of any kind and a production instance held 772k versions for a few dozen live ids, so the migration keeps the newest version of each row and drops the restatements behind it. MEASURED with `go list -json`, never derived. +2: the site-binding store-reference pair (epic memql#5530, issue memql#5538) -- v1:platform:site.binding stops COPYING {storeDomain, storefrontTokenRef} off the store row and starts NAMING it as {storeId}, and the edge reads storeId and nothing else, so an unconverted row would resolve no store and take a live storefront dark at the moment the engine rolled. MEASURED with `go list -json`, never derived. +2: the app-session transcript retirement pair (epic memql#5396, task memql#5398) -- `transcript` and `transcriptBytes` left v1:worker:appSession for rows of the work spine plus one content-addressed Library file, and a stored key its concept no longer declares makes that row unwritable on its next write. MEASURED with `go list -json`, never derived. +4: retired Portal and site health migration pairs, measured with go list. +2: router policy customization migration pair (2026-09-15), measured with go list. -2: the MemoryNodes (concept, id, "createdAt" DESC) index pair LEFT the embed (memql#5252) -- it is a Go migration now, 20260913000000_memory_nodes_concept_id_created_at_idx.go under the same version plus the 20260914000000 verification beside it, because a plain CREATE INDEX IF NOT EXISTS reports success over an interrupted build of the same name, and the per-chunk build has to be chosen by whether the table is a hypertable, which SQL could only do from a DO block, where that build segfaults TimescaleDB 2.29.2. The pair had arrived as +2 in PR #5314 (the latest-per-concept read was a whole-table SkipScan without the index; a production instance outage, 2026-09-13), so this entry is back where it stood before it. MEASURED with `go list -json`, never derived. +2: remaining agent retirement migration pair (#5242). +2: shared WebAuthn challenges up/down pair (memql#5240). memory-nodes/migrations/*.sql (+2: the log_line hypertable up/down pair, epic memql#4893; +2: the edge_request hypertable pair, epic memql#4906; +2: the embedding_cache binding column pair, epic memql#5137 -- the cache is keyed by BINDING now, because two bindings can name one provider at different widths and a vector served under the wrong one is from another geometry entirely; +2: the cluster_status_retired pair, memql#5199 -- removing a concept field makes every stored row that carries it UNWRITABLE, so a retirement without a migration is an upgrade hazard the db-tests lane cannot see, since it runs against a fresh database). +2: the retired-concept-field pair, epic memql#5165 -- deleting a field from a concept makes every stored row carrying it UNWRITABLE, because every schema is additionalProperties:false and the read-merge validates stored keys. MEASURED with `go list -json`, never derived: two epics each added a pair and each bumped 36 to 38 on its own branch, and the answer is 40 rather than either. +8: the FOUR retired-field pairs memql#5210 measured -- the conversational agent fields, the planner retirement's six pointers, the environment collapse, and the retired policy slug. One migration per RETIREMENT CLUSTER rather than per pair, which is what makes eight files carry eighteen (concept, key) repairs. // +2 durable registry tag reservation migrations, measured by CI inventory (2026-10-16).
	"github.com/znasllc-io/memql/integrations/library":  1,   // Shared directory file-kind rules, measured with go list.
	"github.com/znasllc-io/memql/component/envregistry": 1,   // manifest.yaml
	"github.com/znasllc-io/memql/component/errorpages":  4,   // mark.svg and squada-one-latin-400-normal.woff2 (byte copies of brand/mark.svg and brand/fonts/squada-one-latin-400-normal.woff2) + maintenance.html.tmpl + unavailable.html.tmpl: the pages a front door falls back to (2026-10-11 outage)
	// 20 = 18 static + 2 legal, WITH the generated stylesheet present. The old
	// pin of 13 encoded the opposite state: app.css is gitignored and was
	// embedded through a glob, so a tree where nobody had run the CSS build
	// counted one file FEWER and the number here agreed with it. That is the
	// bug embed.go's explicit //go:embed static/app.css now makes impossible --
	// and this count is only reachable after `make identity-tailwind`, which is
	// the point (memql#4268). +6 over that: app.css, favicon.svg, 5 fonts, less
	// the one the old pin was already missing.
	"github.com/znasllc-io/memql/component/identity/web": 25, // +2 plan-passkey.css and plan-passkey.js from the Meli handoff, measured with go list. +1 passkey-window.js, measured with go list (2026-10-21). static/* (incl. generated app.css, favicon.svg, fonts/, check-email.js -- memql#4302, github-app-setup.js) + legal/*.md
	"github.com/znasllc-io/memql/docs":                   1,  // public/language/memql.md
	// Measured 466 after adding the private revision execution recipe and ports.
	// +1: versioned research procedure lesson; measured at 497 by go list and the CI inventory gate.
	// +2: workProgressQuestion and workProgressRecovery templates; CI inventory measured 502 (PR #6091).
	// Source-graph capabilities: 517 DSL files measured with go list on 2026-10-23.
	"github.com/znasllc-io/memql/dsl": 537, // +1: a calls DSL file that landed with capacity Task E10 without this count; measured with go list (2026-12-06). // +1 dsl/calendar/builtins.memql, the Calendar builtins behind the OS Calendar and Callkey bookings; `calendar` already has its token, so no directive moves; measured with go list (2026-11-28). +1 dsl/calls/automations.memql, the calls capability's reconciliation automation; `calls` already has its token, so no directive moves; measured with go list (2026-11-18). +1 dsl/calls/builtins.memql, the calls capability's four operator acts; `calls` already has its token, so no directive moves; measured with go list (2026-11-18). +4 for the `calls` domain -- concepts/shapes/queries/mutations, the generic calls capability; a NEW top-level domain, so dsl/embed.go grew an `all:calls` token beside this number; measured with go list (2026-11-17).+1 dsl/accounts/builtins.memql, the account inventory reads (account row ownership, 2026-11-12); `accounts` already has its token, so no directive moves; measured by the gate. +7 bounded OS resource browse declarations, measured with go list (2026-11-07). +3 for email composition -- dsl/agents/emailComposerAgent.memql, dsl/campaigns/tools.memql and dsl/campaigns/prompts/emailCompose.tmpl, files into existing domains, so no directive moves; measured by the gate after merging main (2026-11-05). +1 explicit Ask message routing template, measured with go list (2026-10-21). +1 workEvidenceCompletion.tmpl, measured with go list (2026-10-18). +1 workReplyReview.tmpl, measured with go list (2026-10-18). +4 model catalog research files, measured with go list after merging main (2026-10-17). +1 workFileEvidence.tmpl, measured by the inventory gate (2026-10-16). +1 workQuickReply.tmpl, measured by TestEmbeddedFileCountsAreStable (2026-10-16). +3 skill seed and evaluation workflow files, measured by the inventory gate (2026-10-13). +4: explicit release knowledge manifest and three versioned lesson sources, measured with go list.  +1 private email installation workflow; measured with go list (2026-10-12). +2 campaign journey proposal prompt declaration and template; measured with go list (2026-10-12). +1: candidate-grounded review logic, measured by the inventory gate and go list. +1: independent image-intent template, measured with go list. +1: revision completion assessment template, measured by the inventory gate. +1: image acquisition planning template, measured by TestEmbeddedFileCountsAreStable. +2: bounded document planning and coverage templates, measured with go list.  +1: feedback image observation template, measured by the inventory gate. +2: research intent and independent app research templates, measured by the inventory gate. +2: per-item revision and research prompt templates, measured by the inventory gate.  +2: Markdown revision prompt declaration and template, measured by the inventory gate. +3: Spine actions and pure recovery logic files, measured by the inventory gate. +2: bounded preparation retirement DSL files, measured with go list.  +2 pure workflow policy files, measured with go list. +6 scoped workflow definitions and capabilities, measured by the gate. +1 workAcknowledgement.tmpl, measured with go list (2026-10-05). +2 Fleet/workbench tool definitions, measured by the gate (2026-10-05). +6 for the `pipelines` domain -- concepts, shapes, queries, mutations, builtins and automations (epic memql#5477). A NEW top-level domain, so dsl/embed.go grew an `all:pipelines` token beside this number; MEASURED from the gate's own message, never derived. +5 encrypted test-inbox domain files (measured 2026-10-01). +1 net: shared work capabilities + checkpoint prompt, retired Ask prompt; +1: composeRoutingPolicy prompt (2026-09-15), measured with go list. memql.toml + all:<domain> x40 (+observability queries -- memql#4208; +shopify thin index -- memql#4137; +campaigns, +integrations -- memql#3323; +portalviews -- memql#3320; +install concepts+actions -- memql#3371; +campaigns builtins -- memql#3348; +campaigns automations -- memql#3461; +platform seeds -- the portal-is-site-1 seed, memql#3711; +library tools -- artifact labels, memql#4290; +platform builtins -- sitePublishFromArtifact, memql#4345); +161 for the GENERATED Shopify mirror and its hand-written neighbours -- 65 concepts, 65 fetch/list selections, 24 bulk documents and two namespace.pins from cmd/shopifyschema (so this number moves whenever allowlist.yaml does), plus the shopify overlay and the new `commerce` domain, less the six thin-index files they superseded (memql#4389); +1 for dsl/cluster/builtins.memql, the release-cut pair (epic memql#4434); +1 for prompts/uiAssistFill.tmpl, the uiAssist suggest domain (memql#4654); +1 for prompts/composeView.tmpl, the describe-a-view prompt (epic memql#4661) -- TWO epics each bumped this to 406 for a DIFFERENT template, so either side of that merge conflict would have been one short and the gate would have caught a file that IS embedded as one that is not; +4 for the `os` domain -- concepts/shapes/queries/mutations, the roaming desktop (epic memql#4746); +6 for the `accounts` domain -- concepts/shapes/queries/mutations/logic/automations, the client registry (epic memql#4800). Note the domain count moved 38 -> 39: `accounts` is the first NEW top-level dsl/ domain since `os`, so the //go:embed directive in dsl/embed.go grew a token as well as this number, and a change that added the directory without the token would leave the tree loading in a `go run` but shipping nothing in the binary; +2 for dsl/observability/builtins.memql and automations.memql -- the log store's eight builtins and its nightly retention sweep (epic memql#4893); +8 for the work spine's two new domains -- `work` (concepts/shapes/queries/mutations, the goal-run-step-journal rows) and `skills` (concepts/shapes/queries/mutations, moved out of agents with skillEdge), epic memql#4962. The domain count moved 39 -> 41 and dsl/embed.go grew `all:work` and `all:skills`; the five skill SEED files moved from dsl/agents/skills/ to dsl/skills/seeds/ and are net zero here, since both trees were already embedded. The retirement half then takes it to 426 at 42 domains: `memory` is dsl/harness/ MOVED, and it nets out oddly because dsl/harness was embedded by dsl/harness_pack.go's OWN directive rather than by this list -- so its files were never counted here, the six that survive the move arrive as additions, and queries.memql plus prompts/decomposeGoal.tmpl are deleted outright. The capture-library trims inside dsl/actions are block deletions in files that still exist and cost nothing. dsl/embed.go grew `all:memory` while losing no token, harness never having been one (that was the point of memql#4190). RE-MEASURED with the command above rather than derived +1 for dsl/skills/builtins.memql -- runScript and captureScript, epic memql#4970. RE-MEASURED against A1's 426 rather than derived from the pre-A1 number: A1 retired dsl/harness, moved the skill seeds and added three domains in the same PR, so any arithmetic over the old figure would have been one or more out and the gate would have read a file that IS embedded as one that is not; +6 for epic A2 (memql#4966) -- dsl/work gains builtins.memql, prompts.memql, automations.memql and three prompt templates. The DOMAIN count does not move: `work` already exists, so A2 adds files to it rather than a //go:embed token. MEASURED from the gate's own count after rebasing onto A1 and A3, never derived -- deriving it is how an earlier figure managed to be wrong in both directions at once. +5 for the `compose` domain -- concepts/shapes/queries/mutations/builtins, the Materializer (epic memql#4977). The DOMAIN count moves 42 -> 43, so dsl/embed.go grew an `all:compose` token as well as this number -- a change that added the directory without the token would leave the tree loading under `go run` and shipping nothing in the binary, which is the failure the `accounts` note above records. MEASURED from the gate's own count, never derived. Epic memql#4988 takes it to 417 at 40 domains: `cognition` and `telephony` are DELETED, so dsl/embed.go LOST two `all:` tokens as well as their files -- the only entry here to have moved DOWN, and the direction is why it needed measuring rather than arithmetic. The 25-file drop is not the two domains' file count: several surviving domains lost individual files (dsl/agents lost its avatarPersona seeds, dsl/common its media concept, dsl/identity its guest mutations) while dsl/bench arrived from main in the same rebase. RE-MEASURED against main's 442 after rebasing, never derived from this branch's own pre-rebase 413. +4 for the `bench` domain -- concepts/shapes/queries/mutations, the proving suite's published record (epic memql#4993). The DOMAIN count moves 43 -> 44 and dsl/embed.go grew an `all:bench` token beside this number; MEASURED from the gate's own message after adding the files, never derived -- the note two entries up records what deriving it costs. +4 for the `bench` domain -- concepts/shapes/queries/mutations, the proving suite's published record (epic memql#4993). The DOMAIN count moves 43 -> 44 and dsl/embed.go grew an `all:bench` token beside this number; MEASURED from the gate's own message after adding the files, never derived -- the note two entries up records what deriving it costs. -8 for epic memql#4984, which retired `portalviews` whole: concepts / shapes / queries / mutations / prompts plus three prompt templates. dsl/embed.go LOST its `all:portalviews` token as well as this number -- a change that deleted the directory without the token would fail to compile rather than ship silently, which is the one direction of this pair that is safe. MEASURED with the command above after the deletion, never derived: the note two entries up records an earlier figure that managed to be wrong in both directions at once. The //go:embed DIRECTIVE goes 40 -> 39 tokens, which is also the number of domain directories on disk (main shed `cognition` and `telephony` in epic memql#4988 before this landed, so the figure is the one measured after BOTH retirements, never either alone). Note that the `x44` at the head of this comment is prose and has drifted two ahead of the directive; the directive is what ships, so measure the tokens rather than continuing the running total -- deriving from the prefix is how the next figure here goes wrong. +1 for dsl/rules/README.md -- the `rules` domain arrives with its README before its constructs (epic memql#5127, the levels/policies/rules language front end). The DOMAIN count moves 39 -> 40 and dsl/embed.go grew an `all:rules` token beside this number; a change that added the directory without the token would leave the tree loading under `go run` and shipping nothing in the binary. Note the ordering: the token had to land in the SAME change as the directory, because //go:embed on a missing directory is a build error while a missing TOKEN is silent -- which is why the README exists at all rather than the directory waiting for rules.memql. MEASURED with the command above, never derived -- and measured TWICE: the first reading was 410, taken in the window between the README landing and dsl/rules/rules.memql landing beside it, so the figure that ships is the one taken after both. +1 of the two is the README, +1 is rules.memql (the six shipped rules). +5 for the `models` domain -- concepts/seeds/shapes/queries/mutations, the curated model catalog (epic memql#5137). The DOMAIN count moves 39 -> 40 and dsl/embed.go grew an `all:models` token beside this number. MEASURED with the command above after adding the files, never derived; and the catalog has its own gate for the failure this one would otherwise catch late -- TestEveryLevelHasAnEntryPerMachineClass reads models/seeds.memql through dsl.Tree(), so a directory added without the token fails there by name rather than as a count that is five out. +3 for the router's own two prompts and their templates -- dsl/router/prompts.memql plus prompts/compileRule.tmpl and prompts/classifyRequest.tmpl (epic memql#5137, D7 and D9). The `router` domain and its token ALREADY EXISTED, so this one moves no directive: it is the cheap half of the pair, and the expensive half is two entries up. MEASURED with the command above after both halves landed -- the +5 note above it was written when the models domain was added and the NUMBER was never moved off 411, so the figure that ships here is the gate's own 419 and not 411+5+3, which happens to agree and would not have if either note were wrong. The directive is 41 tokens against 41 domain directories, counted rather than continued from the prose at the head of this comment, which has drifted. +1 for dsl/router/automations.memql -- the nightly evidence fold (epic memql#5146). The DOMAIN count does NOT move: `all:router` was already a token, so this is a file into an existing domain and dsl/embed.go is untouched. That is the cheaper of the two shapes and the one worth checking FIRST: the expensive failure here is a NEW directory with no token, which loads under `go run` and ships nothing. MEASURED with the command above, never derived. +1 for dsl/memql.toml, the language line every core domain speaks (memql#5357) -- the first ROOT file in the embed, and a directive token of its own (`memql.toml` ahead of the `all:` list) rather than a domain: no domain count moves. MEASURED with the command above, never derived. -2 for the bodies flip (epic memql#5370): dsl/data/logic.memql and dsl/safety/logic.memql are deleted, every logic in them having published and so moved into the automation that called it (D14). No domain count moves: both domains keep their other files. MEASURED with the command above, never derived. +4 for the `procedure` domain -- builtins.memql, automations.memql, prompts.memql and prompts/deriveHole.tmpl, procedure learning's wiring (epic memql#5402). The DOMAIN count moves 40 -> 41 and dsl/embed.go grew an `all:procedure` token beside this number. The token was the LAST thing to land and the first thing to bite: with the directory present and the token absent the tree loaded under `go run` and shipped nothing in the binary, exactly as the `accounts` note above predicts -- what caught it was not this gate but TestLanguageLineWritesNoLineForACoreDomain, because a domain outside the embedded FS is not a core domain and the migrator offered to write it a language line. MEASURED with the command above after the token landed, never derived. +1 for dsl/authoring/seeds.memql -- `seed ladderPolicy primary`, the certification ladder's values (epic memql#5408). The `authoring` domain and its token ALREADY EXISTED, so no directive moves and dsl/embed.go is untouched: a file into an existing domain, the cheap shape. MEASURED with the command above after merging main, never derived. +2 for dsl/work/seeds.memql -- `seed feedbackPolicy feedbackPolicyPrimary`, the values epic memql#5414 decides by -- and dsl/work/prompts/validateStepAnswer.tmpl, the answer validator's template (design D22). The `work` domain and its token ALREADY EXISTED, so no directive moves: two files into an existing domain. MEASURED from the gate's own message, never derived. -1 for dsl/shopify/generated/bulk/Metaobject.graphql (memql#5705): metaobject moved to `reconcile: none` in cmd/shopifyschema/allowlist.yaml -- its list query takes a required `type` argument no sweep can supply, so the domain is webhook-only and the generator stops emitting its bulk document. The `shopify` domain and its token ALREADY EXISTED, so no directive moves: one file out of an existing domain, the cheap shape. MEASURED with the command above after merging main, never derived.
	// +2 for installation revision automation/builtin files; measured at 466 with go list.
	// +2 for installation workload automation/builtin files; combined measured at 468 with go list.
	"github.com/znasllc-io/memql/examples/deploypack":    4, // all:dsl (+memql.toml, the pack's language line -- memql#5357)
	"github.com/znasllc-io/memql/examples/referencepack": 6, // all:dsl (+memql.toml, memql#5357)
	"github.com/znasllc-io/memql/packs/reviewspack":      8, // all:dsl (memql#4139; +memql.toml, memql#5357; +queries.memql and +shapes.memql -- the reads the pack lacked, epic memql#5532). MEASURED, never derived
	"github.com/znasllc-io/memql/packs/wholesalepack":    8, // all:dsl (epic memql#5533): concepts, shapes, queries, mutations, builtins, tools, memql.toml, namespace.pin. The BUILTIN decides and the MUTATION writes -- a builtin's returned nodes are the expression's value and are never persisted. MEASURED, never derived
	"github.com/znasllc-io/memql/examples/shopifypack":   8, // all:dsl -- memql#4138 attach/secrets/sync (+memql.toml, memql#5357; +namespace.pin -- epic memql#5375 retired @namespace, so a pack whose namespace diverges from its directory states it in a one-line pin instead). MEASURED from the gate, never derived
	"github.com/znasllc-io/memql/integrations":           1, // *.json
	"github.com/znasllc-io/memql/integrations/calls":     1, // workflows/catalog.json; measured with go list for the built-in call workflow catalog.
	"github.com/znasllc-io/memql/scripts/install/graph":  5, // install.json uninstall.json (memql#3369; +rebuild.json memql#4245; +install-main.json memql#4430; +update-rebuild.json memql#4578)
}

// embedModulePath is the selector root. Spelled as the module pattern, not
// `./...`, for the same reason the inventory exists: `./...` stops covering a
// package the moment that package moves into a nested module, so the guard
// against a silent embed drop must not itself be silently narrowed by the very
// change it watches for.
const embedModulePath = "github.com/znasllc-io/memql"

// embedRepoRoot is this file's own directory -- the repo root, since this is
// the root package. Derived from runtime.Caller rather than the working
// directory so the command's meaning does not depend on how the test was
// invoked.
func embedRepoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(thisFile)
}

// observedEmbedCounts shells out to `go list -json` and returns
// importPath -> len(EmbedFiles) for every package that embeds anything.
func observedEmbedCounts(t *testing.T) map[string]int {
	t.Helper()

	cmd := exec.Command("go", "list", "-json", embedModulePath+"/...")
	cmd.Dir = embedRepoRoot(t)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		t.Fatalf("go list -json %s/...: %v\n%s\n\n"+
			"A `cannot embed directory X: in different module` here is this guard "+
			"working: a go.mod landed AT an embed pattern's named directory. Move the "+
			"module boundary outside the embedded tree, or move the tree.",
			embedModulePath, err, stderr)
	}

	counts := map[string]int{}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for {
		var pkg struct {
			ImportPath string
			EmbedFiles []string
		}
		if err := dec.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode `go list -json` output: %v", err)
		}
		if len(pkg.EmbedFiles) > 0 {
			counts[pkg.ImportPath] = len(pkg.EmbedFiles)
		}
	}
	if len(counts) == 0 {
		t.Fatal("`go list -json` reported no embedding packages at all -- this guard cannot " +
			"verify what it was written to verify, so it fails closed. Either the selector " +
			"stopped covering the repo or the toolchain output changed shape.")
	}
	return counts
}

// TestEmbeddedFileCountsAreStable is the guard.
func TestEmbeddedFileCountsAreStable(t *testing.T) {
	observed := observedEmbedCounts(t)

	var problems []string
	for _, path := range sortedKeys(embedInventory) {
		want := embedInventory[path]
		got, ok := observed[path]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf(
				"  %s\n      embeds NOTHING; %d files expected", path, want))
		case got < want:
			problems = append(problems, fmt.Sprintf(
				"  %s\n      embeds %d files; %d expected (%d MISSING)", path, got, want, want-got))
		case got > want:
			problems = append(problems, fmt.Sprintf(
				"  %s\n      embeds %d files; %d expected (%d added)", path, got, want, got-want))
		}
	}
	for _, path := range sortedKeys(observed) {
		if _, ok := embedInventory[path]; !ok {
			problems = append(problems, fmt.Sprintf(
				"  %s\n      embeds %d files but is not in embedInventory", path, observed[path]))
		}
	}
	if len(problems) == 0 {
		return
	}

	t.Errorf("the embedded-file inventory has changed.\n\n%s\n\n"+
		"THE FIX depends on which direction this moved.\n\n"+
		"If you deliberately added, removed or moved embedded files: update the\n"+
		"embedInventory map in embed_inventory_test.go to the new counts. Re-measure\n"+
		"with\n\n"+
		"    go list -json %s/... | jq -r 'select(.EmbedFiles) | \"\\(.ImportPath) \\(.EmbedFiles|length)\"'\n\n"+
		"If you did NOT change any embedded file, a MISSING count means a `go.mod`\n"+
		"landed in a SUBDIRECTORY of an embedded tree and silently cut it out of the\n"+
		"embed -- `go build` still exits 0 and prints nothing, which is why this test\n"+
		"exists. Find it with\n\n"+
		"    git ls-files | grep '/go.mod$'\n\n"+
		"and move the module boundary so it does not sit inside dsl/ or\n"+
		"component/database/memory-nodes/. Do not silence this by lowering the count:\n"+
		"the files are not being shipped.",
		strings.Join(problems, "\n"), embedModulePath)
}
