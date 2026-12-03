package main

import (
	"context"
	"errors"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/znasllc-io/memql/component/packages"
	"github.com/znasllc-io/memql/component/pipelines"
)

// memql_package_manifest_test.go -- the engine repository's own pipeline (epic
// memql#5478, issue memql#5496).
//
// memql-package.yaml at the repository root makes this repository a source with
// a pipeline and no apps, with no special case (design record D12). Two readers
// take the file: Deployables' source probe and every pipeline run read it
// through component/packages' one strict decoder, and a run compiles its
// pipeline: block with component/pipelines. These tests read it the same way:
// compileEngineOpening restates component/pipelinerun/tree.go's readPlan step
// for step, and MUST FOLLOW IT when readPlan changes -- a restatement that
// drifts holds the manifest to a compile no run performs. It reads the working
// tree (the tracked files, as a run's tarball holds them), so a manifest that
// would fail its own run fails here first, on the pull request that broke it,
// rather than as the first red check on main.
//
// Beyond "it compiles", they hold three things a reader of the manifest has to
// take on trust otherwise:
//
//   - Both images by digest. The Postgres is ALWAYS asserted. The toolchain
//     digest exists only once build-toolchain-image.yml has run on main, so that
//     test skips while the manifest names the first tag, and fails on any other
//     reference that is not a digest. Nothing here asserts an invented digest.
//   - Three of the copies the manifest carries stay copies: select.dbGated is
//     scripts/ci/db-gated-packages.sh's set, the gate-inputs step runs ci.yml's
//     GATE_PACKAGES, and the postgres service is the image and environment of
//     ci.yml's db-tests service. A tree missing from the first would run its
//     database tests in go-tests, with no database, where they skip -- green
//     over tests that never ran. The manifest's other copies of ci.yml (the
//     commands, the bucket globs, the shard counts, the fuzz targets) are held
//     by nothing, and its header says so.
//   - The db step hands its `go test` a DSN naming the service it declares, and
//     MEMQL_REQUIRE_DB=1, so it fails rather than skips when it cannot connect.

// The images the manifest names. Each repository is a contract: the toolchain
// is what build-toolchain-image.yml publishes, the Postgres is the mirror
// ci.yml's db-tests lane runs.
const (
	manifestToolchainRepository = "ghcr.io/znasllc-io/memql-toolchain"
	manifestPostgresRepository  = "ghcr.io/znasllc-io/ci-timescaledb"
	manifestPostgresService     = "postgres"
)

// The stages and steps of memql-package.yaml, by name. Each step mirrors a lane
// of .github/workflows/ci.yml; the manifest's comments say which.
const (
	manifestStageChecks     = "checks"
	manifestStageTests      = "tests"
	manifestStageGates      = "gates"
	manifestStepGoChecks    = "go-checks"
	manifestStepPathRouting = "path-routing"
	manifestStepGateInputs  = "gate-inputs"
	manifestStepGoTests     = "go-tests"
	manifestStepDBTests     = "db-tests"
	manifestStepFuzz        = "fuzz"
	manifestStepOSChecks    = "os-checks"
)

var (
	// manifestImageByDigest is an immutable image reference, the repository in
	// its first group.
	manifestImageByDigest = regexp.MustCompile(`^([^@\s]+)@sha256:[0-9a-f]{64}$`)
	// manifestShellAssignment is a shell variable assignment, NAME=value.
	manifestShellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// engineManifest reads memql-package.yaml through the reader Deployables' source
// probe and a pipeline run both use: packages.ReadManifest, the strict decoder
// ParseManifest wraps.
func engineManifest(t *testing.T) *packages.Manifest {
	t.Helper()
	m, err := packages.ReadManifest(os.DirFS("."))
	if err != nil {
		t.Fatalf("%s does not read the way a source probe and a pipeline run read it: %v", packages.ManifestName, err)
	}
	if m.Pipeline == nil {
		t.Fatalf("%s declares no pipeline: block, so every run of this repository would fail %s",
			packages.ManifestName, pipelines.CodeNotDeclared)
	}
	return m
}

// engineDeclaredStep is the step of the manifest named name, in any stage.
func engineDeclaredStep(spec *pipelines.Spec, name string) (pipelines.StepSpec, bool) {
	for _, stage := range spec.Stages {
		for _, step := range stage.Steps {
			if step.Name == name {
				return step, true
			}
		}
	}
	return pipelines.StepSpec{}, false
}

// engineStepExports answers the value a step's command hands name to its `go
// test`: an `export NAME=value` line, or NAME=value prefixed to the `go test`
// command itself. Nothing else counts. A commented-out line is no line, and a
// bare NAME=value line sets a variable the shell keeps to itself, which `go
// test` -- and every test binary under it -- never sees.
func engineStepExports(run, name string) (string, bool) {
	var value string
	found := false
	for _, line := range strings.Split(run, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if fields[0] == "export" {
			for _, f := range fields[1:] {
				if v, ok := strings.CutPrefix(f, name+"="); ok {
					value, found = strings.Trim(v, `'"`), true
				}
			}
			continue
		}
		i, prefixed, named := 0, "", false
		for ; i < len(fields) && manifestShellAssignment.MatchString(fields[i]); i++ {
			if v, ok := strings.CutPrefix(fields[i], name+"="); ok {
				prefixed, named = strings.Trim(v, `'"`), true
			}
		}
		if named && i+1 < len(fields) && fields[i] == "go" && fields[i+1] == "test" {
			value, found = prefixed, true
		}
	}
	return value, found
}

// engineTrackedGoTree is the Go tree a run reads: the tracked go.mod, go.work
// and .go files, which is what component/pipelinerun's keepForRun keeps of a
// commit (less the manifest, which engineManifest reads). Listed by `git
// ls-files`, so an untracked file in a working tree cannot change the graph;
// read from the working tree, so an edit to a tracked file can. It also answers
// the whole tracked set, which the openings check their changed paths against.
func engineTrackedGoTree(t *testing.T) (fstest.MapFS, map[string]bool) {
	t.Helper()
	out, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	tree := fstest.MapFS{}
	tracked := map[string]bool{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		tracked[p] = true
		base := path.Base(p)
		if base != "go.mod" && base != "go.work" && !strings.HasSuffix(base, ".go") {
			continue
		}
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree, not yet in a commit
		}
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		tree[p] = &fstest.MapFile{Data: data}
	}
	if len(tree) == 0 {
		t.Fatal("git ls-files listed no Go source: the import graph below would be empty and every opening would prove nothing")
	}
	return tree, tracked
}

// engineImportGraph is the graph a run selects packages from, read from source
// with pipelines.ScanGoTree as component/pipelinerun reads it.
func engineImportGraph(t *testing.T) (*pipelines.Graph, map[string]bool) {
	t.Helper()
	tree, tracked := engineTrackedGoTree(t)
	graph, err := pipelines.ScanGoTree(tree)
	if err != nil {
		t.Fatalf("pipelines.ScanGoTree over the tracked tree: %v", err)
	}
	// A file the graph cannot read makes every affected selection Full, and the
	// pull-request openings below would then pass without compiling the
	// narrowed plan they exist to compile.
	if unread := graph.Incomplete(); len(unread) > 0 {
		t.Fatalf("the import graph could not read %v, so every pull request would select everything", unread)
	}
	if n := len(graph.Packages()); n < 100 {
		t.Fatalf("the import graph holds %d packages: too few to be this repository's", n)
	}
	return graph, tracked
}

// compileEngineOpening compiles the pipeline for one run as
// component/pipelinerun/tree.go's readPlan does, and must change when it does:
// the block validated before anything is computed from it, the mode the event
// decides in the installed DSL, the stages selected by the installed DSL,
// the change list a pull request's compare answers, the import graph facts
// selected by the pinned package policy, and Compile.
//
// The Cockpit trial requires the owner's explicit fleet consent. The separate
// consent guard below proves a cluster-only connection refuses this manifest.
func compileEngineOpening(spec *pipelines.Spec, graph *pipelines.Graph, event pipelines.Event, changed []string) (pipelines.Plan, *pipelines.Refusal) {
	return compileEngineCadence(spec, graph, event, changed, "daily")
}

func compileEngineCadence(spec *pipelines.Spec, graph *pipelines.Graph, event pipelines.Event, changed []string, cadence string) (pipelines.Plan, *pipelines.Refusal) {
	if refusal := pipelines.Validate(spec); refusal != nil {
		return pipelines.Plan{}, refusal
	}
	mode, ok := manifestEventMode(event)
	if !ok {
		return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeEventUnknown, "", "no mode is decided for event %q", event)
	}
	in := pipelines.CompileInput{Mode: mode, Event: event, Compute: pipelines.ComputeClusterAndFleet}
	stageSelection := pipelines.StageSelection{Included: make([]string, 0, len(spec.Stages))}
	for _, stage := range spec.Stages {
		on := stage.On
		if on == nil {
			on = []string{}
		}
		stageCadence := stage.Schedule
		if stageCadence == "" {
			stageCadence = spec.Schedule
		}
		value, err := workflowhost.Run(context.Background(), "pipelineStageIncluded", map[string]any{
			"event": string(event), "mode": string(mode), "on": on,
			"runSchedule": cadence, "stageSchedule": stageCadence,
		}, workflowhost.Options{})
		included, ok := value.(bool)
		if err != nil || !ok {
			return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeStageInvalid, "selection",
				"pipelineStageIncluded returned %T or failed: %v", value, err)
		}
		if included {
			stageSelection.Included = append(stageSelection.Included, stage.Name)
		}
	}
	in.StageSelection = &stageSelection
	changedKnown := mode == pipelines.ModeAffected
	selectionFull := false
	if pipelines.NeedsSelector(spec) {
		var full []string
		if spec.Select != nil {
			full = spec.Select.Full
		}
		facts, err := pipelines.AnalyzeSelection(graph, changed, changedKnown, full)
		if err != nil {
			return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "select/full", "%v", err)
		}
		changedFacts := make([]any, 0, len(facts.Paths))
		for _, path := range facts.Paths {
			changedFacts = append(changedFacts, map[string]any{
				"path": path.Path, "baseName": path.BaseName, "repositoryPath": path.RepositoryPath,
				"vendored": path.Vendored, "configuredFull": path.ConfiguredFull,
			})
		}
		value, err := workflowhost.Run(context.Background(), "pipelinePackageSelection", map[string]any{
			"mode": string(mode), "known": facts.Known, "graphComplete": facts.GraphComplete, "changed": changedFacts,
		}, workflowhost.Options{})
		decisionValue, ok := value.(map[string]any)
		if err != nil || !ok {
			return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/packages",
				"pipelinePackageSelection returned %T or failed: %v", value, err)
		}
		fullCoverage, ok := decisionValue["full"].(bool)
		if !ok {
			return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/packages",
				"pipelinePackageSelection returned %T for full, want bool", decisionValue["full"])
		}
		reason, _ := decisionValue["reason"].(string)
		selection, err := pipelines.ResolveSelection(graph, facts, pipelines.SelectionDecision{Full: fullCoverage, Reason: reason})
		if err != nil {
			return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/packages", "%v", err)
		}
		selectionFull = selection.Full
		in.Selector = pipelines.GraphSelector(graph, selection)
		in.PackagePolicies = map[string]pipelines.PackagePolicy{}
		for _, stage := range spec.Stages {
			for _, step := range stage.Steps {
				if step.Packages == "" {
					continue
				}
				value, err := workflowhost.Run(context.Background(), "pipelinePackageStepSelection", map[string]any{
					"mode": string(mode), "packages": step.Packages, "selectionFull": selection.Full, "only": step.Only,
				}, workflowhost.Options{})
				policyValue, ok := value.(map[string]any)
				if err != nil || !ok {
					return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/packages",
						"pipelinePackageStepSelection returned %T or failed: %v", value, err)
				}
				coverage, coverageOK := policyValue["coverage"].(string)
				filter, filterOK := policyValue["filter"].(string)
				if !coverageOK || !filterOK {
					return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/packages",
						"pipelinePackageStepSelection returned malformed coverage/filter values")
				}
				in.PackagePolicies[pipelines.StepKey(stage.Name, step.Name)] = pipelines.PackagePolicy{Coverage: coverage, Filter: filter}
			}
		}
	}
	if pipelines.NeedsBucketSelection(spec) {
		buckets := pipelines.BucketSelection{Included: []string{}}
		pathsValid := pipelines.RepositoryPathsValid(changed)
		if spec.Select != nil {
			for _, name := range slices.Sorted(maps.Keys(spec.Select.Buckets)) {
				matched, err := pipelines.AnyPathMatches(spec.Select.Buckets[name], changed)
				if err != nil {
					return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/buckets", "%v", err)
				}
				value, err := workflowhost.Run(context.Background(), "pipelineBucketIncluded", map[string]any{
					"mode": string(mode), "known": changedKnown, "changedCount": len(changed),
					"selectionFull": selectionFull, "pathsValid": pathsValid, "matched": matched,
				}, workflowhost.Options{})
				included, ok := value.(bool)
				if err != nil || !ok {
					return pipelines.Plan{}, pipelines.Refuse(pipelines.CodeSelectInvalid, "selection/buckets",
						"pipelineBucketIncluded returned %T or failed: %v", value, err)
				}
				if included {
					buckets.Included = append(buckets.Included, name)
				}
			}
		}
		in.BucketSelection = &buckets
	}
	return pipelines.Compile(spec, in)
}

// Every event that opens a run compiles with no refusal, into its stages in the
// order written (the gates stage for a pull request and a push only), every step in the
// toolchain image on the fleet, the db step beside its Postgres; and each
// opening runs, skips and leaves out what the manifest says it does.
func TestEngineManifestCompilesForEveryOpening(t *testing.T) {
	spec := engineManifest(t).Pipeline
	graph, tracked := engineImportGraph(t)
	postgres, ok := spec.Services[manifestPostgresService]
	if !ok {
		t.Fatalf("the pipeline declares no %q service, so the db-gated trees have nothing to test against", manifestPostgresService)
	}

	fullStages := []string{manifestStageChecks, "cockpit", "delivery-artifacts", "vulnerabilities", "secrets-current", manifestStageTests, "installer-smoke"}
	pushStages := []string{manifestStageChecks, "cockpit", "delivery-artifacts", "vulnerabilities", "secrets-current", manifestStageTests, manifestStageGates, "installer-smoke", "inventory"}
	pullRequestStages := []string{manifestStageChecks, "cockpit", "delivery-artifacts", "vulnerabilities", "secrets-current", manifestStageTests, manifestStageGates, "installer-smoke", "dependency-proposal", "dependency-proposal-write"}
	every := []string{manifestStepGoChecks, manifestStepPathRouting,
		manifestStepGoTests, manifestStepDBTests, manifestStepFuzz, manifestStepOSChecks,
		"sdk-ts-typecheck", "viewkit-checks", "utcp-conformance", "proving"}
	always := []string{manifestStepGoChecks, manifestStepPathRouting, manifestStepFuzz,
		"sdk-ts-typecheck", "viewkit-checks", "utcp-conformance", "proving"}
	openings := []struct {
		name    string
		event   pipelines.Event
		changed []string
		stages  []string
		// runs must be planned and not skipped, skips planned and skipped, absent
		// not planned at all. A step in none of them depends on what the import
		// graph says.
		runs, skips, absent []string
	}{
		// A push may carry a go-tests slice forward from an earlier push
		// (component/pipelinerun/carry.go), and the gate packages read files the
		// import graph does not see, so a push runs the gates as a pull request
		// does. A merge group and a release test every package in go-tests, the
		// gate packages among them, so the gates stage is absent there.
		{name: "a push to the default branch", event: pipelines.EventPush, stages: pushStages,
			runs: append(slices.Clone(every), manifestStepGateInputs)},
		{name: "a merge group", event: pipelines.EventMergeGroup, stages: fullStages,
			runs: every, absent: []string{manifestStepGateInputs}},
		{name: "a release", event: pipelines.EventRelease, stages: []string{manifestStageChecks, "cockpit", "delivery-artifacts", "vulnerabilities", manifestStageTests, "inventory", "cockpit-release", "release-files", "build-tools", "client-images", "images"},
			runs: every, absent: []string{manifestStepGateInputs}},
		// A scheduled scan selects only its explicit opt-in stages; default
		// stages such as checks and history scans are intentionally absent.
		{name: "a daily scheduled security scan", event: pipelines.EventSchedule,
			stages: []string{"vulnerabilities", "repository-audit"}, absent: []string{manifestStepGateInputs}},
		// The compiler of this very manifest: Go source only, and the db-gated
		// driver (component/pipelinerun) imports it, so the change reaches both
		// test steps and the filesystem-gates bucket.
		{
			name: "a pull request changing Go", event: pipelines.EventPullRequest,
			changed: []string{"component/pipelines/compile.go"}, stages: pullRequestStages,
			runs:  append(slices.Clone(always), manifestStepGoTests, manifestStepDBTests, manifestStepGateInputs),
			skips: []string{manifestStepOSChecks},
		},
		// Not Go source, so the gate packages run; nothing the OS shell reads.
		{
			name: "a pull request changing only docs", event: pipelines.EventPullRequest,
			changed: []string{"docs/public/overview/quickstart.md"}, stages: pullRequestStages,
			runs:  append(slices.Clone(always), manifestStepGateInputs),
			skips: []string{manifestStepOSChecks},
		},
		{
			name: "a child integration source needs the filesystem gates", event: pipelines.EventPullRequest,
			changed: []string{"integrations/pipelinesteps/fleet_test.go"}, stages: pullRequestStages,
			runs:  append(slices.Clone(always), manifestStepGateInputs),
			skips: []string{manifestStepOSChecks},
		},
		// The OS shell: os-checks must RUN. A typo in the os bucket would skip it
		// on every pull request that changes the shell, green over a client
		// nothing tested (the memql#2972 shape). The change reaches no db-gated
		// package, so no Postgres starts for it.
		{
			name: "a pull request changing the OS shell", event: pipelines.EventPullRequest,
			changed: []string{"clients/os/src/main.tsx"}, stages: pullRequestStages,
			runs:  append(slices.Clone(always), manifestStepGateInputs, manifestStepOSChecks),
			skips: []string{manifestStepDBTests},
		},
		{
			name: "a worker protocol change checks the OS fleet contract", event: pipelines.EventPullRequest,
			changed: []string{"integrations/agent/worker/pipeline_purpose.go"}, stages: pullRequestStages,
			runs: append(slices.Clone(always), manifestStepGateInputs, manifestStepOSChecks),
		},
	}

	for _, o := range openings {
		t.Run(o.name, func(t *testing.T) {
			for _, p := range o.changed {
				if !tracked[p] {
					t.Fatalf("%s is not a tracked file, so this opening no longer changes what it says it does; pick another path of the same kind", p)
				}
			}
			plan, refusal := compileEngineOpening(spec, graph, o.event, o.changed)
			if refusal != nil {
				t.Fatalf("the run would fail before any step started: %v", refusal)
			}

			var stages []string
			for _, stage := range plan.Stages {
				stages = append(stages, stage.Name)
			}
			if !slices.Equal(stages, o.stages) {
				t.Errorf("the plan's stages are %v, want %v: checks first, so a change that does not build starts no "+
					"test, and the gates after the tests, so a red gate never skips one", stages, o.stages)
			}

			byName := map[string][]pipelines.Step{}
			for _, step := range plan.Steps() {
				byName[step.Name] = append(byName[step.Name], step)
				if step.RunAfterFailure != (step.Stage == "analysis" || step.Stage == "inventory" || step.Stage == "security-reports" || step.Stage == "vulnerabilities" || step.Stage == "secrets-current" || step.Stage == "secrets-history" || step.Stage == "repository-audit" || step.Stage == "documentation-audit" || step.Stage == "dependency-proposal" || step.Stage == "dependency-proposal-write") {
					t.Errorf("failure policy was lost or leaked to another stage: %+v", step)
				}
				if step.Kind == pipelines.StepRepositoryChange {
					change := step.RepositoryChange
					if o.event != pipelines.EventPullRequest || step.Stage != "dependency-proposal-write" || change == nil || change.Rule != "dependabot-go-tidy" || change.Step != "dependency-proposal.tidy" || change.Path != ".reports/dependency-proposal.json" || step.Image != "" || step.Run != "" || step.Execution != "" || len(step.Secrets) != 0 || step.GitHubReadToken {
						t.Errorf("dependency update lost its driver-owned proposal contract: %+v", step)
					}
					continue
				}
				if step.Kind == pipelines.StepSARIF {
					if step.Stage != "security-reports" || step.SARIF == nil || step.Image != "" || step.Run != "" || step.Execution != "" || len(step.Secrets) != 0 {
						t.Errorf("report lost its driver-owned artifact contract: %+v", step)
					}
					continue
				}
				if step.Kind != pipelines.StepCommand || step.Image != expectedEngineStepImage(spec, step.Name) {
					t.Errorf("step %s is a %s step in %q; every step is a command in the toolchain image %q",
						step.Key, step.Kind, step.Image, spec.Image)
				}
				if engineMacEditorHost(step.Name) {
					if step.Placement != pipelines.PlacementFleet || step.Execution != pipelines.ExecutionNative || step.Platform != "darwin/arm64" || len(step.Caches) != 0 || len(step.Services) != 0 || !slices.Equal(step.Needs, []string{"macos_tooling"}) {
						t.Errorf("Mac editor host lost its explicit native contract: %+v", step)
					}
					continue
				}
				if engineCockpitHost(step.Stage, step.Name) {
					checkCockpitHost(t, step)
					continue
				}
				if engineDeliveryHost(step.Stage, step.Name) {
					checkDeliveryHost(t, step)
					continue
				}
				if engineInstallerHost(step.Stage, step.Name) {
					if step.Placement != pipelines.PlacementFleet || step.Execution != pipelines.ExecutionNative || step.Platform != "linux/amd64" || len(step.Caches) != 0 || len(step.Services) != 0 || !slices.Equal(step.Needs, []string{"docker"}) || !slices.Equal(step.Artifacts, []string{".memql-install-evidence"}) {
						t.Errorf("installer fixture lost its explicit host and evidence contract: %+v", step)
					}
					continue
				}
				if step.Stage == "documentation-audit" {
					if step.Name != "docs-current" || step.Placement != pipelines.PlacementFleet || step.Execution != pipelines.ExecutionContainer || step.Platform != "linux/amd64" || len(step.Caches) != 0 || len(step.Services) != 0 || len(step.Secrets) != 0 || step.GitHubReadToken || len(step.Needs) != 0 {
						t.Errorf("public documentation audit must use an isolated external Fleet container without credentials: %+v", step)
					}
					continue
				}
				// A portable step is a Linux amd64 container: a Workbench Job, or
				// the Fleet-first pool, which starts it on an owner's machine when
				// one is free within the compute policy's wait and otherwise runs
				// the same Workbench Job (memql-package.yaml's header).
				if (step.Placement != pipelines.PlacementCluster && step.Placement != pipelines.PlacementPool) || step.Execution != pipelines.ExecutionContainer || step.Platform != "linux/amd64" {
					t.Errorf("step %s must use a Linux amd64 container on the cluster or the pool: %+v", step.Key, step)
				}
				// A pool step may carry verification (the owner's decision, 2026-11-06):
				// its pass counts between pushes, and a release runs it on the cluster
				// and stands only on a cluster pass. It never carries a credential, which
				// must not leave the cluster for a placement the policy chooses.
				if step.Placement == pipelines.PlacementPool && (len(step.Secrets) != 0 || step.GitHubReadToken || step.ImagePullSecret != "") {
					t.Errorf("pool step %s must carry no credential: %+v", step.Key, step)
				}
				// A pool step names its memory, because the two places it can run
				// default differently: the memql-pipelines namespace's LimitRange
				// gives a cluster container 4 GiB, a Fleet machine's Cockpit 2 GiB
				// (DefaultPipelineContainerMemoryMiB). go-checks passed on the
				// cluster and was killed for memory on a Fleet machine on
				// 2026-11-06 with neither number in the manifest. Named, a machine
				// whose policy allows less refuses the step before it starts and the
				// pool falls back to the cluster instead of failing it.
				if step.Placement == pipelines.PlacementPool && step.MemoryMiB == 0 {
					t.Errorf("pool step %s must declare memoryMiB; the cluster and a Fleet machine default differently", step.Key)
				}
				if len(step.Needs) > 0 {
					t.Errorf("container step %s asks for host needs %v", step.Key, step.Needs)
				}
			}

			for _, step := range byName[manifestStepDBTests] {
				got, ok := step.Services[manifestPostgresService]
				if len(step.Services) != 1 || !ok || got.Image != postgres.Image || got.Ready != postgres.Ready || !maps.Equal(got.Env, postgres.Env) {
					t.Errorf("step %s carries services %v, want only %q (%s): the db-gated trees test against that sidecar",
						step.Key, step.Services, manifestPostgresService, postgres.Image)
				}
			}
			for _, name := range o.runs {
				steps := byName[name]
				if len(steps) == 0 {
					t.Errorf("step %s is not planned; the manifest no longer runs what this opening expects", name)
				}
				for _, step := range steps {
					if step.Skip != nil {
						t.Errorf("step %s is skipped (%s: %s), and this opening must run it", step.Key, step.Skip.Code, step.Skip.Reason)
					}
				}
			}
			for _, name := range o.skips {
				steps := byName[name]
				if len(steps) == 0 {
					t.Errorf("step %s is not planned; a skipped step is still planned, so the manifest lost it", name)
				}
				for _, step := range steps {
					if step.Skip == nil {
						t.Errorf("step %s runs, and this opening must skip it: nothing it reads changed", step.Key)
					}
				}
			}
			for _, name := range o.absent {
				if steps := byName[name]; len(steps) > 0 {
					t.Errorf("step %s is planned (%s), and this opening must leave it out: a full run tests its packages in go-tests",
						name, steps[0].Key)
				}
			}

			if mode, _ := manifestEventMode(o.event); mode == pipelines.ModeFull && o.event != pipelines.EventSchedule {
				checkEngineTestsPartitionEveryPackage(t, spec, graph, byName)
			}
		})
	}
}

func TestEngineWeeklyAuditContainsOnlyScheduledExpensiveWork(t *testing.T) {
	spec := engineManifest(t).Pipeline
	graph, _ := engineImportGraph(t)
	plan, refusal := compileEngineCadence(spec, graph, pipelines.EventSchedule, nil, "weekly")
	if refusal != nil {
		t.Fatal(refusal)
	}
	var stages []string
	for _, step := range plan.Steps() {
		if !slices.Contains(stages, step.Stage) {
			stages = append(stages, step.Stage)
		}
	}
	if !slices.Equal(stages, []string{"installer-lifecycle", "documentation-audit", "analysis", "inventory", "security-reports"}) {
		t.Fatalf("weekly stages = %v", stages)
	}
}

// checkEngineTestsPartitionEveryPackage holds a full run's two test steps to
// every package of the graph between them, each exactly once, both split into
// shards. Which side a package lands on is the steps' `only:`;
// TestEngineManifestDBStepReachesItsService holds db-tests to the db-gated one.
func checkEngineTestsPartitionEveryPackage(t *testing.T, spec *pipelines.Spec, graph *pipelines.Graph, byName map[string][]pipelines.Step) {
	t.Helper()
	seen := map[string]string{}
	for _, name := range []string{manifestStepGoTests, manifestStepDBTests} {
		declared, _ := engineDeclaredStep(spec, name)
		if n := len(byName[name]); n < 2 || n > declared.Shards {
			t.Errorf("a full run plans %s as %d step(s), want 2 to %d shards", name, n, declared.Shards)
		}
		for _, step := range byName[name] {
			for _, pkg := range step.Packages {
				if other, dup := seen[pkg]; dup {
					t.Errorf("%s runs in both %s and %s", pkg, other, step.Key)
				}
				seen[pkg] = step.Key
			}
		}
	}
	var missing []string
	for _, p := range graph.Packages() {
		if _, ok := seen[p.ImportPath]; !ok {
			missing = append(missing, p.ImportPath)
		}
	}
	if len(missing) > 0 {
		t.Errorf("a full run tests %d package(s) in neither go-tests nor db-tests, first %s", len(missing), missing[0])
	}
}

// Pin the disposable Postgres service and require the local credentials that
// every database suite uses. A movable tag cannot identify a qualified fixture.
func TestEngineManifestPostgresServiceIsPinnedByDigest(t *testing.T) {
	spec := engineManifest(t).Pipeline
	postgres, ok := spec.Services[manifestPostgresService]
	if !ok {
		t.Fatalf("the pipeline declares no %q service", manifestPostgresService)
	}
	m := manifestImageByDigest.FindStringSubmatch(postgres.Image)
	if m == nil || m[1] != manifestPostgresRepository {
		t.Fatalf("services.%s.image is %q; it must be %s@sha256:<digest>. A tag moves under every run that names it.",
			manifestPostgresService, postgres.Image, manifestPostgresRepository)
	}
	if strings.TrimSpace(postgres.Ready) == "" {
		t.Errorf("services.%s declares no ready probe, so a step could start before its database accepts a connection", manifestPostgresService)
	}

	for key, want := range map[string]string{"POSTGRES_USER": "memql", "POSTGRES_PASSWORD": "memql_dev", "POSTGRES_DB": "memql"} {
		if postgres.Env[key] != want {
			t.Errorf("services.%s.env.%s = %q, want %q", manifestPostgresService, key, postgres.Env[key], want)
		}
	}
	if !strings.Contains(postgres.Ready, "-h localhost") || !strings.Contains(postgres.Ready, "-U memql") {
		t.Error("Postgres readiness must test the same TCP endpoint and user the suites use")
	}

}

// The step's Postgres is a throwaway, so it never waits on the disk. A build
// node's steps share one disk, and on a workstation that disk saturates: during
// the preflight run on #6018 (2026-10-11) a one-row commit on the cluster's own
// database took 4.2 s while the tests stage built and ran, and a db test's read
// deadline expired inside its commit (component/node, `i/o timeout`). The three
// settings change only what survives a crash, which a test database never needs,
// so every query sees the same database it would with them on. initdb takes
// `-c` from PostgreSQL 16; the image runs 16.
func TestEngineManifestPostgresServiceDoesNotWaitOnTheDisk(t *testing.T) {
	postgres, ok := engineManifest(t).Pipeline.Services[manifestPostgresService]
	if !ok {
		t.Fatalf("the pipeline declares no %q service", manifestPostgresService)
	}
	args := " " + strings.Join(strings.Fields(postgres.Env["POSTGRES_INITDB_ARGS"]), " ") + " "
	for _, setting := range []string{"fsync=off", "synchronous_commit=off", "full_page_writes=off"} {
		if !strings.Contains(args, " -c "+setting+" ") {
			t.Errorf("services.%s.env.POSTGRES_INITDB_ARGS does not set -c %s, so a commit waits on a shared disk", manifestPostgresService, setting)
		}
	}
}

// The step's Postgres is the same database wherever the step runs. The image
// tunes itself on first start (timescaledb-tune) from the memory and CPUs its
// container is given, and the two surfaces give different amounts: the cluster's
// LimitRange gives a service 4 GiB, Cockpit runs every service with --memory=2g.
// Left to derive them, the cluster got max_connections=50 and the Fleet 25, and
// integrations/library's TestDocumentRevisionWorkflow needs about 27: db-tests#4
// failed "too many clients" on CyberPC (3fe2e0ee1's run, 2026-11-06) after
// passing on the cluster in every run before. Pinning the three inputs makes the
// tuning a function of this manifest alone. Memory is the Fleet's hard cap, so
// shared_buffers and work_mem never assume more than a Fleet service may use.
func TestEngineManifestPostgresServiceTunesTheSameOnEverySurface(t *testing.T) {
	postgres, ok := engineManifest(t).Pipeline.Services[manifestPostgresService]
	if !ok {
		t.Fatalf("the pipeline declares no %q service", manifestPostgresService)
	}
	for key, want := range map[string]string{"TS_TUNE_MEMORY": "2GB", "TS_TUNE_NUM_CPUS": "2"} {
		if postgres.Env[key] != want {
			t.Errorf("services.%s.env.%s = %q, want %q: the image would tune from whatever its surface gives it", manifestPostgresService, key, postgres.Env[key], want)
		}
	}
	// Every db suite has passed at 50 on the cluster; the measured peak is 27.
	conns, err := strconv.Atoi(postgres.Env["TS_TUNE_MAX_CONNS"])
	if err != nil || conns < 50 {
		t.Errorf("services.%s.env.TS_TUNE_MAX_CONNS = %q; pin a whole number of at least 50, or a Fleet service tunes itself to 25 connections", manifestPostgresService, postgres.Env["TS_TUNE_MAX_CONNS"])
	}
	if postgres.Env["NO_TS_TUNE"] != "" {
		t.Errorf("services.%s.env.NO_TS_TUNE skips tuning, which leaves the image's untuned defaults rather than the pinned ones", manifestPostgresService)
	}
}

// The toolchain image is pinned by digest: the one build-toolchain-image.yml's
// run summary printed. A tag can be re-pushed (with allow_overwrite); a digest
// names one image for good.
func TestEngineManifestToolchainImageIsPinnedByDigest(t *testing.T) {
	image := engineManifest(t).Pipeline.Image
	m := manifestImageByDigest.FindStringSubmatch(image)
	if m == nil || m[1] != manifestToolchainRepository {
		t.Fatalf("pipeline.image is %q; it must be %s@sha256:<digest>, the digest build-toolchain-image.yml's run summary prints",
			image, manifestToolchainRepository)
	}
}

// select.dbGated is scripts/ci/db-gated-packages.sh's set, asked of the script
// itself: the one canonical list, which ci.yml's planner and scripts/cidb read
// too. A tree it gains that the manifest lacks runs in go-tests with no
// database, where its tests skip.
func TestEngineManifestDBGatedTreesAreTheScriptsTrees(t *testing.T) {
	spec := engineManifest(t).Pipeline
	out, err := exec.Command("bash", path.Join("scripts", "ci", "db-gated-packages.sh"), "--trees").Output()
	if err != nil {
		t.Fatalf("scripts/ci/db-gated-packages.sh --trees: %v", err)
	}
	want := strings.Fields(string(out))
	if len(want) == 0 {
		t.Fatal("scripts/ci/db-gated-packages.sh --trees printed nothing, so this comparison would prove nothing")
	}
	var got []string
	if spec.Select != nil {
		got = slices.Clone(spec.Select.DBGated)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("select.dbGated is not scripts/ci/db-gated-packages.sh --trees:\n  missing from the manifest: %v\n  not in the script:         %v\n"+
			"Copy the script's list into select.dbGated; the script is the canonical set.",
			engineSetMinus(want, got), engineSetMinus(got, want))
	}
}

// These gates read repository files by path, outside the Go import graph.
// Preserve their package coverage for documentation and manifest-only PRs.
func TestEngineManifestGateStepRunsRepositoryGatePackages(t *testing.T) {
	spec := engineManifest(t).Pipeline
	step, ok := engineDeclaredStep(spec, manifestStepGateInputs)
	if !ok {
		t.Fatalf("the pipeline has no %s step, so a pull request changing only docs or manifests runs no gate", manifestStepGateInputs)
	}
	var got []string
	for _, line := range strings.Split(step.Run, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
			continue
		}
		for _, f := range fields[2:] {
			if strings.HasPrefix(f, "./") {
				got = append(got, f)
			}
		}
	}
	want := strings.Fields("./ ./integrations ./integrations/customdomain ./integrations/compose ./cmd/envscan/... ./component/architecture/... ./component/envregistry/... ./scripts/... ./test/dslconformance/... ./examples/... ./component/auth/... ./deploy/...")
	if !slices.Contains(got, "./integrations") {
		t.Error("gate-inputs must run ./integrations: its SHA-256 contract reads child Go source by path, outside the import graph")
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the %s step runs %v; required repository-reading gate packages are %v",
			manifestStepGateInputs, got, want)
	}
}

// The gate step builds the architecture call graph on every pull request (ci.yml
// skipped it there with RUN_GATES=true, which this native step does not set), so
// its packages need room: on the build pool component/architecture measured 154s
// to over 300s and the step's packages 680s to 900s of test time (2026-10-26/27).
// The 300s package bound and the 20m default step deadline failed memql#6325
// twice on code that passes in 80-95s locally under the same flags. Memory is the
// same story: the namespace's default 4Gi killed the step on memql#6394. The
// measurements live on the step in memql-package.yaml. Its 2026-11-27 outer
// timeout now holds a 45-minute aggregate floor without changing per-package
// timeouts or resources; passing the new native run remains required.
func TestEngineManifestGateStepHasHeadroom(t *testing.T) {
	step, ok := engineDeclaredStep(engineManifest(t).Pipeline, manifestStepGateInputs)
	if !ok {
		t.Fatalf("the pipeline has no %s step", manifestStepGateInputs)
	}
	if step.MemoryMiB < 6144 {
		t.Errorf("the %s step declares %d MiB; it needs at least 6144, because the default 4Gi killed it (exit 137)", manifestStepGateInputs, step.MemoryMiB)
	}
	deadline := pipelines.DefaultStepTimeout
	if step.Timeout != "" {
		d, err := time.ParseDuration(step.Timeout)
		if err != nil {
			t.Fatalf("the %s step's timeout %q is not a duration: %v", manifestStepGateInputs, step.Timeout, err)
		}
		deadline = d
	}
	if deadline < 45*time.Minute {
		t.Errorf("the %s step's deadline is %s; it needs at least 45m for the aggregate compile and gate suite; per-package bounds remain separate", manifestStepGateInputs, deadline)
	}
	for _, line := range strings.Split(step.Run, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
			continue
		}
		// go test's own default is 10m, which is room enough.
		bound := 10 * time.Minute
		for _, f := range fields[2:] {
			if v, ok := strings.CutPrefix(f, "-timeout="); ok {
				d, err := time.ParseDuration(v)
				if err != nil {
					t.Fatalf("the %s step's go test -timeout %q is not a duration: %v", manifestStepGateInputs, v, err)
				}
				bound = d
			}
		}
		if bound < 600*time.Second {
			t.Errorf("the %s step's go test -timeout is %s; component/architecture alone has needed over 300s on the build pool", manifestStepGateInputs, bound)
		}
	}
}

// go-tests runs component/architecture with its call graph on every full run,
// the same package and flags that put the gate step at 6144 MiB. Its shards had
// the namespace's default 4Gi, and the shard holding that package was killed at
// it (exit 137) on main's 9b5a76da1 (2026-11-02) and 3792c5b4e (2026-11-03),
// both partway into the architecture test, with the same Go source passing on
// other runs. The measurement lives on the step in memql-package.yaml; this
// holds the floor.
func TestEngineManifestGoTestsStepHasHeadroom(t *testing.T) {
	step, ok := engineDeclaredStep(engineManifest(t).Pipeline, manifestStepGoTests)
	if !ok {
		t.Fatalf("the pipeline has no %s step", manifestStepGoTests)
	}
	if step.MemoryMiB < 6144 {
		t.Errorf("the %s step declares %d MiB; it needs at least 6144, because the default 4Gi killed the shard running component/architecture (exit 137)", manifestStepGoTests, step.MemoryMiB)
	}
}

// The db step's `go test` gets a DSN naming the sidecar it declares -- the pod's
// own localhost, the service's user, password and database -- and
// MEMQL_REQUIRE_DB=1, which turns a database it cannot reach into a failure
// rather than a step of skips. Both have to reach `go test`
// (engineStepExports): a commented-out or unexported assignment does not.
func TestEngineManifestDBStepReachesItsService(t *testing.T) {
	spec := engineManifest(t).Pipeline
	step, ok := engineDeclaredStep(spec, manifestStepDBTests)
	if !ok {
		t.Fatalf("the pipeline has no %s step, so no db-gated package runs with a database", manifestStepDBTests)
	}
	if step.Only != pipelines.OnlyDBGated || !slices.Contains(step.Services, manifestPostgresService) {
		t.Errorf("step %s is only %q with services %v; it must take the db-gated packages (only: %s) beside %q",
			manifestStepDBTests, step.Only, step.Services, pipelines.OnlyDBGated, manifestPostgresService)
	}
	postgres := spec.Services[manifestPostgresService]

	raw, ok := engineStepExports(step.Run, "MEMQL_DATABASE_DSN")
	if !ok {
		t.Fatalf("step %s does not hand MEMQL_DATABASE_DSN to its go test (an `export` line, or a prefix on the go test "+
			"line), so its tests look for whatever database the default names", manifestStepDBTests)
	}
	dsn, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("step %s's MEMQL_DATABASE_DSN does not parse: %v", manifestStepDBTests, err)
	}
	password, _ := dsn.User.Password()
	switch {
	case dsn.Hostname() != "localhost" && dsn.Hostname() != "127.0.0.1":
		t.Errorf("the DSN names host %q; a sidecar shares the step's pod network, so its database is on localhost", dsn.Hostname())
	case dsn.Port() != "" && dsn.Port() != "5432":
		t.Errorf("the DSN names port %s; the %s sidecar listens on 5432", dsn.Port(), manifestPostgresService)
	case dsn.User.Username() != postgres.Env["POSTGRES_USER"]:
		t.Errorf("the DSN's user %q is not the %s service's POSTGRES_USER %q",
			dsn.User.Username(), manifestPostgresService, postgres.Env["POSTGRES_USER"])
	case password != postgres.Env["POSTGRES_PASSWORD"]:
		t.Errorf("the DSN's password is not the %s service's POSTGRES_PASSWORD", manifestPostgresService)
	case strings.TrimPrefix(dsn.Path, "/") != postgres.Env["POSTGRES_DB"]:
		t.Errorf("the DSN names database %q and the %s service creates %q", strings.TrimPrefix(dsn.Path, "/"), manifestPostgresService, postgres.Env["POSTGRES_DB"])
	}
	if v, ok := engineStepExports(step.Run, "MEMQL_REQUIRE_DB"); !ok || v != "1" {
		t.Errorf("step %s does not hand MEMQL_REQUIRE_DB=1 to its go test (got %q), so a database it cannot reach turns "+
			"every db-gated test into a skip and the step green", manifestStepDBTests, v)
	}
}

// Each form engineStepExports admits, and each it refuses: the refusals are the
// ones that would let a broken db step pass the test above.
func TestEngineStepExportsSeesOnlyWhatGoTestReceives(t *testing.T) {
	for _, tc := range []struct {
		name, run string
		want      string
		ok        bool
	}{
		{"an export line", "export X=1\ngo test ./...", "1", true},
		{"one of several exports", "export A=a X='2' B=b\ngo test ./...", "2", true},
		{"a prefix on the go test line", "X=3 go test ./...", "3", true},
		{"one of several prefixes", "A=a X=4 go test ./...", "4", true},
		{"a bare assignment the shell keeps", "X=1\ngo test ./...", "", false},
		{"a commented-out export", "# export X=1\ngo test ./...", "", false},
		{"a prefix on another command", "X=1 psql -c 'select 1'\ngo test ./...", "", false},
		{"another variable", "export XY=1\ngo test ./...", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := engineStepExports(tc.run, "X")
			if got != tc.want || ok != tc.ok {
				t.Errorf("engineStepExports(%q, X) = %q, %v; want %q, %v", tc.run, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// engineSetMinus is a's entries that b lacks.
func engineSetMinus(a, b []string) []string {
	var out []string
	for _, s := range a {
		if !slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}

// Mac editor hosts, Linux installer fixtures and the external public-site
// probe require fleet consent. Other portable checks run in containers: on the
// cluster, or through the Fleet-first pool (the owner's decisions, 2026-11-05 and
// 2026-11-06; memql-package.yaml's header). A pool step may start on an owner's
// machine, so it carries no credential and no image build: a credential must not
// leave the cluster for a placement the policy chooses. It may carry
// verification: a Fleet pass counts between pushes, and a release runs the step
// on the cluster and stands only on a cluster pass
// (component/pipelines/verification.go).
func TestEngineManifestRequiresConsentForMacEditorHosts(t *testing.T) {
	spec := engineManifest(t).Pipeline
	refusal := pipelines.Consent(spec, pipelines.ComputeCluster, nil)
	if refusal == nil || refusal.Code != pipelines.CodeFleetNotConsented {
		t.Fatalf("Mac hosts must refuse without fleet consent: %v", refusal)
	}
	if refusal := pipelines.Consent(spec, pipelines.ComputeClusterAndFleet, nil); refusal != nil {
		t.Fatal(refusal)
	}
	hosts := 0
	for _, stage := range spec.Stages {
		for _, step := range stage.Steps {
			if engineMacEditorHost(step.Name) {
				hosts++
				continue
			}
			if engineCockpitHost(stage.Name, step.Name) {
				continue // exact host contract is exercised in every compiled opening
			}
			if engineDeliveryHost(stage.Name, step.Name) {
				continue // disposable providers need the consented Docker host
			}
			if engineInstallerHost(stage.Name, step.Name) {
				continue // exact fixture contracts are compiled above and in scripts/ci
			}
			if stage.Name == "documentation-audit" && step.Name == "docs-current" {
				if pipelines.PlacementOf(step) != pipelines.PlacementFleet || step.Execution != pipelines.ExecutionContainer {
					t.Errorf("public documentation probe must use a Fleet container: %+v", step)
				}
				continue
			}
			switch pipelines.PlacementOf(step) {
			case pipelines.PlacementCluster:
			case pipelines.PlacementPool:
				if len(step.Secrets) != 0 || step.GitHubReadToken || step.ImagePullSecret != "" || step.ImageBuild != nil || step.SARIF != nil || step.RepositoryChange != nil {
					t.Errorf("pool check %s must carry no credential, image build or external effect: %+v", step.Name, step)
				}
			default:
				t.Errorf("portable check %s requires a host", step.Name)
			}
		}
	}
	if hosts != 3 {
		t.Fatalf("expected three Mac host cases, found %d", hosts)
	}
}

func engineMacEditorHost(name string) bool {
	return slices.Contains([]string{"productivity-web-darwin-stable", "productivity-desktop-darwin-1-91-0", "productivity-desktop-darwin-stable"}, name)
}

func expectedEngineStepImage(spec *pipelines.Spec, name string) string {
	declared, _ := engineDeclaredStep(spec, name)
	if declared.ImageBuild != nil || declared.Execution == pipelines.ExecutionNative {
		return "" // native hosts and the fixed image builder use no step-container image
	}
	if declared.Image != "" {
		return declared.Image
	}
	return spec.Image
}

func manifestEventMode(event pipelines.Event) (pipelines.Mode, bool) {
	value, err := workflowhost.Run(context.Background(), "pipelineModeForEvent", map[string]any{"event": string(event)}, workflowhost.Options{})
	mode, _ := value.(string)
	return pipelines.Mode(mode), err == nil && mode != ""
}

func TestEngineSecurityAnalysisKeepsLanguagesAndInventories(t *testing.T) {
	spec := engineManifest(t).Pipeline
	for name, command := range map[string]string{
		"codeql-go":         "--language=go",
		"codeql-javascript": "--language=javascript-typescript",
		"codeql-python":     "--language=python",
		"sbom":              "scripts/ci/sbom.py",
	} {
		step, ok := engineDeclaredStep(spec, name)
		if !ok || !strings.Contains(step.Run, command) || len(step.Artifacts) == 0 {
			t.Fatalf("%s lost its analysis or retained reports: %+v", name, step)
		}
	}
}

func engineInstallerHost(stage, name string) bool {
	return stage == "installer-smoke" && name == "no-cluster" ||
		stage == "installer-lifecycle" && slices.Contains([]string{"round-trip", "repair", "upgrade", "from-source", "pipelines"}, name)
}
