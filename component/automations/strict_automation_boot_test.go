package automations_test

// strict_automation_boot_test.go -- coverage for the strict automation boot
// gate (memql#2830). Before it, LoadFromUnifiedTree swallowed EVERY compile
// error behind a `continue`: a malformed automation was dropped with a WARN,
// the node booted green, and the workflow was silently missing. Forcing every
// automation to fail compile yielded `LoadAll -> 0 automations, err=<nil>`.
//
// The gate refuses that. NO load problem is exempt -- the old
// "not found in registry" exemption was dead code that could only ever have
// swallowed genuine defects, so it is gone (see the note at the compile-error
// branch in unified_loader.go). Two properties must NOT regress:
//   - MEMQL_DSL_ALLOW_SKIPS remains the operator break-glass;
//   - `_`/`.`-prefixed directories remain soft-disabled, so parking a WIP
//     automation in `<domain>/_disabled/` does not refuse boot.

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/znasllc-io/memql/component/automations"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/dslfs"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// withLanguageLine adds the engine's own language line to a throwaway domain
// tree, as every real bundle domain must carry one (memql#5357), so each test
// sees only the problem its fixture is about.
func withLanguageLine(tree fstest.MapFS) fstest.MapFS {
	line := dslfs.Manifest{Language: langparser.LanguageVersion, Edition: langparser.Edition}
	tree[dslfs.ManifestFile] = &fstest.MapFile{Data: []byte(line.Render())}
	return tree
}

// loadedRegistry mirrors app/database.go's concept load so these tests run
// against the same registry a booting node has.
//
// The registry is NOT what makes these tests work: automation slice
// compilation on this path does not resolve concepts, so a nil or empty
// registry yields the same 31 automations. It is here for boot fidelity, not
// coverage -- do not read it as exercising concept resolution.
func loadedRegistry(t *testing.T) concept.Registry {
	t.Helper()
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	return concept.DefaultRegistry()
}

// TestStrictAutomationBoot_EmbeddedTreeIsClean is the healthy-path guard: the
// shipped tree loads every automation cleanly, so the gate never false-fails a
// healthy fleet. This is also the measurement that made the flip safe -- if a
// future edit lands a malformed automation, this test catches it here rather
// than as a refused boot in staging.
func TestStrictAutomationBoot_EmbeddedTreeIsClean(t *testing.T) {
	t.Setenv(memql.AllowSkipsEnvVar, "") // strict regardless of ambient env
	loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

	loaded, err := loader.LoadAll()
	if err != nil {
		t.Fatalf("the shipped automation tree must load clean under strict boot, got: %v", err)
	}
	if len(loaded) == 0 {
		t.Fatal("expected the shipped tree to yield automations; zero means the loader silently blanked the tree -- the exact #2830 failure mode")
	}
	// Pin the COUNT, not just non-emptiness. "err == nil && len > 0" would
	// still pass if a future edit dropped an automation, which is the very
	// failure mode this guard exists to catch. Bump deliberately when adding
	// or removing an automation.
	if len(loaded) != shippedAutomationCount {
		t.Fatalf("shipped automation count = %d, want %d. If you added or removed an automation, update shippedAutomationCount; if you did not, an automation is being silently dropped (#2830).", len(loaded), shippedAutomationCount)
	}
}

// shippedAutomationCount is the number of automations the embedded tree
// yields. Measured when the strict gate landed (memql#2830); 31 -> 32 when
// campaigns gained ingestCampaignFeedback (memql#3461); 32 -> 31 when
// purgeExpiredPolicyTraces went with the rest of the dead policyTrace
// subsystem (memql#4114); 31 -> 33 when shopify gained applyShopifyInboundProduct + reconcileShopifyIndex (memql#4137);
// 33 -> 35 when library gained indexFileOnCreate + archiveFileOnArtifactArchive (memql#4340);
// 35 -> 37 when platform gained dispatchInboundToConnector + reconcileMirroredDomains, the
// data-origins sync runtime's two drivers (epic memql#4378);
// 37 -> 41 when deployment gained the instance lifecycle verbs -- provisionInstance,
// installInstance, repairInstance and the bringUpInstance composition over the first
// two (epic memql#4463); 41 -> 42 with deprovisionInstance, the lifecycle's
// destructive verb (memql#4469); 42 -> 43 with seedSelfAccount, the accounts
// domain's boot seed for the owner's own company (epic memql#4800); 43 -> 44
// with reconcileCustomDomains, the custom-domain verification + provisioning
// sweep (epic memql#4805); 44 -> 46 with the two D11 package update feeds --
// notePackageUpstreamFromWebhook and pollPackageUpstreams (epic memql#4794);
// 46 -> 47 with logsRetentionSweep, the log store's nightly archive-then-delete
// sweep (epic memql#4893); 47 -> 48 with sweepAbandonedPackageDeployments, the
// two-minutely close of a deploy whose node stopped answering (epic
// memql#4900); 48 -> 50 with the work spine's two sweeps --
// sweepWaitingWorkRuns (resume a due timer wait or re-claim an abandoned run)
// and workJournalRetentionSweep (fold the run summary, then archive-then-delete
// the journal) -- epic memql#4966.
//
// The constant read 47 when memql#5048 arrived, not the 50 the line above
// leaves you expecting: three automations went out between those changes
// without a line recorded here. Noted rather than quietly overwritten, because
// the history is the only thing that makes this number auditable, and a gap in
// it is the reason to distrust the next entry.
//
// 47 -> 50 with the three work-spine TEMPLATES: invokeAgent and
// produceArtifact (memql#5048), which `agent()` and the produceArtifact tool
// open goals against, and trainSpecialist (memql#5051), which replaced the
// Plan dispatcher. All three carry @template rather than a trigger -- they are
// invoked by the run that names them.
//
// 50 -> 49 with killSwitchSuspendsRunningPlans, deleted in memql#5053 -- it
// selected Plans on a field runs do not carry. The enforced computer-use kill
// switch is the pre-dispatch gate in integrations/agent/worker/dispatch.go,
// which was untouched throughout.
//
// 49 -> 50 with killSwitchCancelsComputerUseRuns, its successor on the work
// spine (memql#5066). Worth recording that the deletion's third reason -- "it
// had never fired (memql#2870)" -- was wrong: 8ef364cd7 fixed that on
// 2026-07-27, six weeks before the deletion, and the doc comment asserting it
// survived its own fix. The successor selects runs through
// v1:worker:invocation.runId instead of a Plan field, which is why it needs no
// new field on v1:work:run.
//
// 50 -> 51 with workerModelPullStaleSweep (epic memql#5103), the two-minutely
// close of a model pull whose agent replica has gone. It is the sibling of
// sweepAbandonedPackageDeployments both in cadence and in reason: a pull is
// claimed by exactly one replica, so nothing raises an event when the process
// holding it dies, and without a sweep the OS shows a progress bar that will
// never move again.
//
// 51 -> 53 with the scanner's two (epic memql#5146). workerModelProbeStaleSweep
// is workerModelPullStaleSweep's twin, for the same reason in the same words: a
// probe is claimed by exactly one replica, so nothing raises an event when the
// process holding it dies, and the OS shows a suite that will never finish.
// routingEvidenceFold is the nightly read of a week of router decisions that
// PROPOSES a demotion and applies none.
//
// The pair is the argument for keeping this a COUNT rather than a list: both
// arrived in one epic, and a list would have been updated by taking the diff,
// which is the operation that cannot notice a third automation silently
// dropped in the same change.
//
// 53 -> 56 in epic memql#5165 (groups and grants): ensureAccountGroup and
// archiveAccountGroup give an account its group and take it away with the
// account, and reconcileAccountDomains walks each client's own domain toward
// proof of ownership. Three added, none removed -- and the count is what
// SAYS none was removed, which is exactly the check a diff of a list could
// not have made.
// materializeFile adds the Materializer's known execution template.
// checkDeployableHealth adds the bounded website readiness sweep.
//
// 60 -> 61 in epic memql#5531 (storefront preview): recordPreviewOrderObservation
// is the FOURTH and only passive observation of a preview -- an order arriving
// in the mirror under a store somebody is exercising a candidate against. One
// added, none removed, which is what the count says and a diff of a list could
// not have.
//
// 61 -> 62 in epic memql#5327 (fleet connection hardening):
// workerStaleConnectionSweep is the third worker sweep, clearing
// connectedNodeId stamps nobody is holding. One added, none removed -- which
// is what the count SAYS and a diff of a list could not have.
//
// 62 -> 64 ON THE MERGE, and MEASURED rather than added. This branch took the
// constant 61 -> 62 while epic memql#5402 took it 61 -> 63 underneath; adding
// the two intentions gives 64 and so does asking the loader, but only one of
// those is evidence. The loader was asked, the way this file's own #5168 note
// insists -- two arithmetics agreeing is not a measurement.
// 64 -> 67 after merging organization management: group renames and operator
// membership on user create/update. Measured by the strict loader on this tree.
//
// 67 -> 71 in epic memql#5408 (procedure certification and replay), MEASURED
// after merging main: replayLearnedProcedure is the @template compile names
// when the ladder says a learned procedure serves, onProcedurePromotionDecided
// applies the one human approval, and demoteProcedures and retireProcedures are
// the ladder's two sweeps. Four added, none removed; learnFromSucceededRun
// gained a filter and is the same automation.
//
// 71 -> 73 in epic memql#5414 (intervention, feedback and reusable
// decomposition): validateGoalAnswer checks a finished goal run's answer before
// a person looks (design D22), and sweepConstructReuse decides every
// construct's reuse label from the evidence (D24). Two added, none removed;
// measured by the strict loader on this tree.
//
// 73 -> 74 in the same epic (#5418): catalogSucceededSections catalogues the
// sections a succeeded goal run worked out live, so the next goal asking for
// the same section is served it instead of planning it again (D24). One
// added, none removed; measured by the strict loader on this tree.
// reviseLibraryDocument adds the human-approved document revision template.
//
// 75 -> 77 in epic memql#5477 (pipelines, the seam): the new `pipelines`
// domain's two triggers. triggerPipelinesOnGitHubDelivery opens runs from a
// staged GitHub delivery, and pollPipelines is the every-minute poll and
// recovery, placed on agent replicas behind its own `pipelines-poll` lease
// (app/automation_schedule_placement.go). Two added, none removed; measured by
// the strict loader on this tree.
// 77 -> 78 with workerAppSessionStaleSweep, the fourth worker sweep and the
// one v1:worker:appSession's status description promised before it existed:
// a session is held by one replica and only that replica ends its row, so a
// pod restart left it at `running` for good. One added, none removed;
// measured by the strict loader on this tree.
// 78 -> 80: conversation source updates and completed background runs index
// private semantic evidence without depending on an open Ask viewer.
// 80 -> 81 with publishEngineRelease, the owner-invoked template that publishes
// only the exact repository, commit and version reviewed in a dry run (#5853).
// 81 -> 82: the shipped, callable pipeline orchestration workflow.
// Scoped recipes and declarative catalogs are included in the same strict boot.
// 131 -> 133: candidate preparation and separately approved publication recipes.
// 133 -> 134: assemble a candidate from declared completed pipeline runs.
// 134 -> 136: separately create/reconcile drafts and promote verified releases.
// 136 -> 138: private artifact admission and bounded preparation retirement recipes,
// measured together by strict boot after merging both installed definitions.
// 138 -> 139: private receiving preparation recipe, measured after combining
// preparation and retirement on the same installed tree.
// 139 -> 140: private revision execution recipe; measured by strict boot.
// 140 -> 141: private workload observation recipe; measured by strict boot.
// 141 -> 142: private rollback preparation recipe; measured by strict boot.
// 142 -> 143: sealed pipelineStageIncluded policy; stage applicability is now
// decided by the pinned core pipeline workflow rather than Go.
// 143 -> 146: sealed package coverage, per-step package source/filter, and
// path-bucket decisions now run through the pinned core pipeline workflow.
// 146 -> 147: the daily opt-in pipeline security scan is installed.
// 150 -> 156: Spine execution, tool fallback and localized recovery recipes.
// 156 -> 157: Bounded document planning and coverage review recipe.
// 157 -> 158: DSL-owned evidence limits for replanning completed work.
// 158 -> 161: campaign journey proposal, drain and step workflows.
// 161 -> 162: bounded initial Azure email installation workflow.
// 163 -> 164: explicit selected capability corpus installation recipe.
// 164 -> 165: owned task retrieval of reviewed Training lessons.
// 165 -> 166: bounded provider-call recovery before any proposed tool dispatch.
// 166 -> 168: explicit release knowledge publication and scheduled indexing.
// 168 -> 169: hourly declared-concept retention, integrated with the above.
// Measured after integrating skill context and the evaluation runner (memql#6080).
// 171 -> 173: agentWorkProgressRecovery and agentWorkContextRecovery; the
// strict loader measured both recovery templates in PR #6091 CI.
// 173 -> 174: pipelineSARIFDelivery, the scoped report publication recipe;
// measured by the strict loader in PR #6146 CI.
// 174 -> 175: pre-file evidence assessment, measured by the strict loader.
// 175 -> 177: two catalog research automations, measured after merging main.
// 177 -> 178: bounded optional clarification policy pinned with the Spine.
// 178 -> 179: agentWorkReplyCompletion, the bounded missing-evidence policy.
// 179 -> 182: pipelineArtifactRetentionPolicy, retirePipelineArtifacts and
// sweepPipelineArtifacts; measured by the strict loader in PR #6270 CI.
// 182 -> 184: releasePublishedInputRetentionPolicy and sweepPublishedReleaseInputs;
// measured by the strict loader in the native retention release.
// +1 askMessageRouting from the consolidated Ask routing PRs; measured by
// TestStrictAutomationBoot_EmbeddedTreeIsClean on 2026-10-21.
// 185 -> 192: four pipeline policy templates (supersession, reconciliation,
// maintenance and evidence reuse), installationCompletionWorkflow, and the
// installation overlay proposal/observation templates. Measured by the strict
// loader after the delivery redesign; seven added, none removed.
// 192 -> 193: pipelineIndependentReviewPolicy, the opt-in review template;
// measured by the strict loader in PR #6288 CI on 2026-10-24.
// 193 -> 194: tickPipelineTrains, the release train's one-minute step
// (design record 2026-10-27).
// 194 -> 195: pipelineComputePlacementPolicy, the Fleet/cloud placement policy.
// 195 -> 196: agentWorkOutcomeRecovery, the bounded inference-only reporting
// conversion policy.
// 196 -> 195: tickPipelineTrains, with release trains (owner decision
// 2026-11-05); measured by the strict loader.
// 195 -> 196: composeEmailRun, the email composition's one-step run on the
// Apps route (campaigns, 2026-11-05).
// 196 -> 197: reclaimClosedChunkSpace, the nightly closed-chunk compaction
// that gives back the space retention deletes leave in closed MemoryNodes
// chunks (2026-11-06). One added, none removed; measured by the strict loader.
// 197 -> 198: enrollLegacyPipelineLogs, the scheduled enrollment of step logs
// written before logs had upload receipts (2026-11-08). One added, none removed.
// 198 -> 199: pipelineSecurityRemediation, the private retained-report-to-goal
// workflow (2026-11-08). One added, none removed; measured by the strict loader.
// 199 -> 200: purgeRetiredPipelineArtifacts, the sweep's page for an
// installation preparation's captures, which only removes the Library entries
// of files its cleanup already retired (2026-11-08). One added, none removed;
// measured by the strict loader.
// 200 -> 201: siteStatisticsRollupSweep, the five-minute fold of the edge's
// request log into website statistics (2026-11-08). One added, none removed;
// measured by the strict loader.
// 201 -> 202: geoCountryRefreshSweep, the daily check that downloads DB-IP's
// monthly country database (2026-11-08). One added, none removed; measured by
// the strict loader.
// 202 -> 203: emailStatisticsRollupSweep, the five-minute fold of campaign
// deliveries, engagement and consent events into the email statistics facts
// (2026-11-08). One added, none removed; measured by the strict loader.
// 203 -> 204: continueQueuedBackfills, the five-minute pass that carries every
// queued or running backfill on, in rounds, for four minutes (2026-11-11). One
// added, none removed; measured by the strict loader.
// 204 -> 205: retryFailedInboundDeliveries, the one-minute pass that tries
// again the failed inbound deliveries whose next try has come (2026-11-11).
// One added, none removed; measured by the strict loader.
// 205 -> 206: watchShopifyStores, the five-minute pass that records every
// store's verdict and tells its owner when it stops being recorded and when it
// is back (2026-11-11). One added, none removed; measured by the strict loader.
// 206 -> 207: storeStatisticsRollupSweep, the one-minute walk of every store's
// mirrored orders, lines and refunds into the store statistics facts
// (2026-11-12). One added, none removed; measured by the strict loader.
// 207 -> 208: storeStatisticsCheckSweep, the hourly check of every store's
// statistics facts against its mirrored rows (2026-11-12). One added, none
// removed; measured by the strict loader.
// 208 -> 209: reconcileCalls, the thirty-second pass that repairs every open
// call against its media server (the calls capability, 2026-11-18). One added,
// none removed; measured by the strict loader.
// 209 -> 210: applyMediaEvent, which applies each of the calls media server's
// webhooks, staged on the inbound seam, to the call it names (the calls
// capability, 2026-11-18). One added, none removed; measured by the strict
// loader.
// 210 -> 211: vendorKeysDailyCheck, the daily listing of the vendor's models
// with every API key nothing has used or checked for a day (vendor accounts,
// 2026-11-22). One added, none removed; measured by the strict loader.
// 211 -> 212: vendorKeysOwnerNotices, the ten-minute pass that mails the owner
// of each API key that stopped working, once per fall (vendor accounts,
// 2026-11-22). One added, none removed; measured by the strict loader.
// 212 -> 213: endSharesOnArtifactArchive, which ends every share of a Library
// file its owner archived (file sharing, 2026-11-18). One added, none removed.
// 213 -> 214: memoryIndexTick, the memory index job's minute tick that
// rebuilds, backfills and flips memory search (memory-search switch,
// 2026-11-24). One added, none removed; measured by the strict loader.
// 214 -> 215: memoryIndexRetentionSweep, the daily drop of the retired
// models' indexes past their 30 days (memory-search switch, 2026-11-24). One
// added, none removed; measured by the strict loader.
// 215 -> 216: accountNotices, the one-minute pass that sends the account
// notices a change to a client account wrote (client approval, step 2,
// 2026-11-29). One added, none removed; measured by the strict loader.
// 216 -> 217: deliverCallTranscripts, the one-minute pass that closes call
// transcripts, sends the copies their readers asked for and hands removed
// words to the native purge (call transcripts, 2026-12-01). One added, none
// removed. Each branch took the count 215 -> 216 on its own; the merge of the
// two (2026-12-01) carries both, measured by the strict loader on the merged
// tree.
// 217 -> 218: reportPipelineStageInvestigation, the template for a failed
// pipeline stage's investigation. The strict loader includes it from dsl/pipelines.
// 218 -> 219: notePackageVersionOnSiteChange, which decides a source's deployed
// version again when one of its sites changes, so a promoted candidate counts
// (promoted candidate as deployed version, 2026-12-06). One added, none
// removed; measured by the strict loader.
// 219 -> 222: auditCallsCapacity, notifyCallsCapacity and
// reportCallsCapacityMonthly, the calls capacity audit and the owner's capacity
// notices (E10-E11 of the calls capacity build). Three added, none removed;
// measured by the strict loader.
const shippedAutomationCount = 222

//
// 56 -> 57 in epic memql#5168 (the per-account front door):
// reconcileAccountFrontDoors, a SECOND sweep beside reconcileCustomDomains
// rather than a step inside it -- steps run in order and a failing one stops
// what follows, so folding them would make one client's DNS provider timing
// out the reason another client's front door stopped being reconciled.
//
// MEASURED, NOT ADDED. This rebase landed on top of #5165, which had taken the
// same constant 53 -> 56 while this branch took it 53 -> 54. Adding the two
// intentions gives 57 and so does measuring, but only one of those is evidence
// -- the loader was asked, the way #5165's own author asked it about the
// embedded-file count for the same reason.

// TestStrictAutomationBoot_MalformedAutomationRefusesBoot is the core
// acceptance test: a malformed automation injected as a throwaway domain (the
// same RegisterTree path a product DSL bundle mounts through) makes LoadAll
// return an error instead of dropping it.
//
// Failing-first check: with the `continue` restored in LoadFromUnifiedTree,
// LoadAll returns (automations, nil) and this test fails on the nil error.
func TestStrictAutomationBoot_MalformedAutomationRefusesBoot(t *testing.T) {
	const domain = "s2830fixturebadautomation"
	// Balanced braces so slice extraction finds the block, but a body the
	// automation compiler rejects. Precisely: the garbage inside `steps { }`
	// produces no diagnostic of its own -- `steps` is not the step keyword, so
	// the rewriter sees an automation with no steps and fails with "at least
	// one `step` is required". Either way it is a compile error that must not
	// be swallowed, which is what this pins.
	fixture := fstest.MapFS{
		"automations.memql": {Data: []byte(
			"" +
				"@description(\"bad\")\n" +
				"@trigger(event=\"node.created\", concept=\"v1:cluster:node\")\n" +
				"automation fixtureBadAutomation {\n" +
				"  steps {\n" +
				"    broken ==== &&&& not-a-step\n" +
				"  }\n" +
				"}\n")},
	}
	memqldsl.RegisterTree(domain, withLanguageLine(fixture))
	t.Cleanup(func() { memqldsl.UnregisterTree(domain) })

	t.Run("refuses without escape hatch", func(t *testing.T) {
		t.Setenv(memql.AllowSkipsEnvVar, "")
		loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

		_, err := loader.LoadAll()
		if err == nil {
			t.Fatal("LoadAll must FAIL when an automation cannot compile and the break-glass is unset -- a silently-dropped automation is the #2830 defect")
		}
		if !strings.Contains(err.Error(), "strict automation load refused") {
			t.Fatalf("expected a strict-boot refusal, got: %v", err)
		}
		if !strings.Contains(err.Error(), "fixtureBadAutomation") {
			t.Fatalf("the refusal must NAME the offending automation so the operator can fix it, got: %v", err)
		}
		if !strings.Contains(err.Error(), memql.AllowSkipsEnvVar) {
			t.Fatalf("the refusal must point at the %s break-glass, got: %v", memql.AllowSkipsEnvVar, err)
		}
	})

	t.Run("boots with escape hatch, healthy automations still load", func(t *testing.T) {
		t.Setenv(memql.AllowSkipsEnvVar, "1")
		loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

		loaded, err := loader.LoadAll()
		if err != nil {
			t.Fatalf("LoadAll must SUCCEED with %s=1 (break-glass): %v", memql.AllowSkipsEnvVar, err)
		}
		if len(loaded) == 0 {
			t.Fatal("the break-glass must still load the healthy automations, not blank the tree")
		}
		for _, a := range loaded {
			if a.Name == "fixtureBadAutomation" {
				t.Fatal("the malformed automation must not be returned as runnable")
			}
		}
	})
}

// TestStrictAutomationBoot_TerseHeaderRefusesBoot: the retired terse header,
// `automation NAME @trigger(...) => logic L`, matches neither automation
// header the slicer looks for, so without a slicing of its own it would be
// absent from the load without a word (memql#2830). It is sliced as its line,
// and the parser refuses it by name (body_terse_retired, epic memql#5370).
func TestStrictAutomationBoot_TerseHeaderRefusesBoot(t *testing.T) {
	const domain = "s2830fixtureterseheader"
	fixture := fstest.MapFS{
		"automations.memql": {Data: []byte(
			// memqlmigrate:keep -- the retired terse header is the case.
			"automation fixtureTerse @trigger(event=\"system.startup\") => logic logicSomething\n")},
	}
	memqldsl.RegisterTree(domain, withLanguageLine(fixture))
	t.Cleanup(func() { memqldsl.UnregisterTree(domain) })

	t.Run("refuses without escape hatch", func(t *testing.T) {
		t.Setenv(memql.AllowSkipsEnvVar, "")
		loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

		_, err := loader.LoadAll()
		if err == nil {
			t.Fatal("a retired terse header must refuse boot, not vanish")
		}
		if !strings.Contains(err.Error(), "body_terse_retired") {
			t.Fatalf("the refusal must name the retired form, got: %v", err)
		}
		if !strings.Contains(err.Error(), domain) {
			t.Fatalf("the refusal must name the offending file, got: %v", err)
		}
	})

	t.Run("boots with escape hatch", func(t *testing.T) {
		t.Setenv(memql.AllowSkipsEnvVar, "1")
		loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

		loaded, err := loader.LoadAll()
		if err != nil {
			t.Fatalf("LoadAll must SUCCEED with %s=1 (break-glass): %v", memql.AllowSkipsEnvVar, err)
		}
		if len(loaded) != shippedAutomationCount {
			t.Fatalf("break-glass must still load the healthy tree: got %d, want %d", len(loaded), shippedAutomationCount)
		}
	})
}

// TestStrictAutomationBoot_SoftDisabledDirsAreSkipped pins the walker
// convention. Every other DSL walker (dslfs.WalkMemqlFiles, the actions and
// capability loaders) skips `_`/`.`-prefixed directories as soft-disabled or
// hidden, and dsl/runtime_mount.go documents that for MEMQL_DSL_PATH bundles.
//
// This walker had no such filter. That was harmless while a drop was a silent
// WARN, but once a load problem REFUSES the load, a product bundle parking a
// WIP automation in `<domain>/_disabled/automations.memql` would take the
// whole fleet down over a file the rest of the DSL system considers disabled.
// Found in review round 2 of memql#2830.
func TestStrictAutomationBoot_SoftDisabledDirsAreSkipped(t *testing.T) {
	// Deliberately unparseable: if the directory is walked at all, this
	// refuses. Its silence is the assertion.
	broken := &fstest.MapFile{Data: []byte(
		"@trigger(event=\"system.startup\")\n" +
			"automation fixtureParkedAutomation {\n" +
			"  ==== garbage &&&& not-a-step\n" +
			"}\n")}

	for _, dir := range []string{"_disabled", ".attic"} {
		t.Run(dir, func(t *testing.T) {
			const domain = "s2830fixturesoftdisabled"
			memqldsl.RegisterTree(domain, withLanguageLine(fstest.MapFS{dir + "/automations.memql": broken}))
			t.Cleanup(func() { memqldsl.UnregisterTree(domain) })

			t.Setenv(memql.AllowSkipsEnvVar, "")
			loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

			loaded, err := loader.LoadAll()
			if err != nil {
				t.Fatalf("a %s/ directory is soft-disabled and must not be walked, got: %v", dir, err)
			}
			if len(loaded) != shippedAutomationCount {
				t.Fatalf("soft-disabled dir must contribute nothing: got %d, want %d", len(loaded), shippedAutomationCount)
			}
		})
	}
}

// TestStrictAutomationBoot_UnextractableHeaderRefusesLoad covers the drop
// phase that had NO signal at all -- not even a WARN. An automation with
// unbalanced braces, or whose opening `{` sits on the next line, was never
// turned into a slice and simply vanished: `LoadAll -> 31, err=<nil>` with a
// workflow missing. Unbalanced braces is the most common malformed shape, so
// before this it was the loudest bug with the quietest failure. Found in
// review round 2 of memql#2830.
func TestStrictAutomationBoot_UnextractableHeaderRefusesLoad(t *testing.T) {
	cases := map[string]string{
		"unbalanced braces": "@trigger(event=\"system.startup\")\n" +
			"automation fixtureUnbalanced {\n" +
			"  persist := mutation createSpawnEvent(nodeId: \"a\", nodeType: \"b\", action: \"stopped\", reason: \"r\")\n",
		"brace on next line": "@trigger(event=\"system.startup\")\n" +
			"automation fixtureBraceNextLine\n" +
			"{\n" +
			"  persist := mutation createSpawnEvent(nodeId: \"a\", nodeType: \"b\", action: \"stopped\", reason: \"r\")\n" +
			"}\n",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			const domain = "s2830fixtureunextractable"
			memqldsl.RegisterTree(domain, withLanguageLine(fstest.MapFS{"automations.memql": {Data: []byte(src)}}))
			t.Cleanup(func() { memqldsl.UnregisterTree(domain) })

			t.Setenv(memql.AllowSkipsEnvVar, "")
			loader := automations.NewLoader(automations.LoaderOptions{Registry: loadedRegistry(t)})

			_, err := loader.LoadAll()
			if err == nil {
				t.Fatal("an automation that cannot be extracted must refuse the load -- vanishing with zero signal is the #2830 defect")
			}
			if !strings.Contains(err.Error(), "extract") {
				t.Fatalf("the refusal must identify the extract phase, got: %v", err)
			}
		})
	}
}
