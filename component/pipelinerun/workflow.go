package pipelinerun

// The DSL owns sequence, parallelism and failure policy. This host binds its
// bounded operations to ONE claimed run. It uses the ordinary automation
// interpreter and authored-action binder, with the pipeline's existing required
// journal as the authority for effects. Control frames are reconstructed from
// immutable input and saved receipts on recovery; no second work run is opened.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/actions"
	"github.com/znasllc-io/memql/component/actions/pin"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/automations/steps"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/pipelines"
	"github.com/znasllc-io/memql/core/id"
)

const defaultPipelineWorkflow = "runPipelineStages"

type workflowProgram struct {
	root        string
	definitions map[string]*automations.Automation
	actions     map[string]*actions.Registry
	fingerprint string
	snapshot    *workflowhost.Snapshot
}

var installedPipelineWorkflows = sync.OnceValues(func() (map[string]*automations.Automation, error) {
	loaded, err := automations.NewLoader(automations.LoaderOptions{}).LoadAll()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*automations.Automation, len(loaded))
	for _, a := range loaded {
		byName[a.Name] = a
	}
	return byName, nil
})

func loadPipelineWorkflow(name string) (*automations.Automation, error) {
	all, err := installedPipelineWorkflows()
	if err != nil {
		return nil, err
	}
	a := all[name]
	if a == nil {
		return nil, fmt.Errorf("pipeline workflow %q is not installed", name)
	}
	return a, nil
}

func (dr *runDriver) prepareWorkflow(name string) error {
	if dr.run.PolicySnapshot != nil {
		snapshot, err := readPipelinePolicy(dr.run.PolicySnapshot)
		if err != nil {
			return err
		}
		if name != "" && name != snapshot.Entry {
			return fmt.Errorf("source workflow %q differs from the installed delivery binding %q", name, snapshot.Entry)
		}
		dr.workflow = &workflowProgram{root: snapshot.Entry, fingerprint: snapshot.Version, snapshot: snapshot}
		return nil
	}
	if name == "" {
		name = defaultPipelineWorkflow
	}
	load := dr.d.LoadWorkflow
	if load == nil {
		load = loadPipelineWorkflow
	}
	reg := actions.Default()
	if err := actions.DefaultLoadError(); err != nil {
		return err
	}
	p := &workflowProgram{root: name, definitions: map[string]*automations.Automation{}, actions: map[string]*actions.Registry{}}
	identities := map[string]any{}
	visiting := map[string]bool{}
	var visit func(string) error
	var walk func([]*automations.Step) error
	walk = func(list []*automations.Step) error {
		for _, step := range list {
			switch step.Type {
			case automations.StepTypeExpression, automations.StepTypeReturn:
			case automations.StepTypeFunction:
				if step.Function == nil || (step.Function.Name != "pipelineReviewPullRequest" && step.Function.Name != "pipelineReportMergeGroupReview" && step.Function.Name != "pipelineWorkflowFacts" && step.Function.Name != "pipelineSkipStep" && step.Function.Name != "pipelineReportPublish" && step.Function.Name != "pipelineReportObserve" && step.Function.Name != "pipelineSecurityRead" && step.Function.Name != "pipelineSecurityOpenGoal") {
					return fmt.Errorf("pipeline workflow step %q calls a function outside its run-scoped contract", step.ID)
				}
			case automations.StepTypeAction:
				if step.Action == nil || step.Action.Surface != "" {
					return fmt.Errorf("pipeline workflow actions use the claimed run's execution surface")
				}
				ref, err := pin.Parse(step.Action.Ref)
				if err != nil {
					return err
				}
				var a *actions.Action
				if ref.Floating {
					a, _ = reg.LookupLatest(ref.ID)
				} else {
					a, _ = reg.Lookup(ref.ID, ref.Version)
				}
				if a == nil || (a.Capability != "integration.pipelines.executeStep" && a.Capability != "integration.pipelines.reportProgress") {
					return fmt.Errorf("pipeline action %q is outside its run-scoped contract", step.Action.Ref)
				}
				// Floating references resolve once for this run. Retaining the
				// live registry would execute a later version under the old hash.
				if p.actions[step.Action.Ref] == nil {
					copy := *a
					copy.Params = append([]actions.Param(nil), a.Params...)
					copy.CallArgs = append([]actions.CallArg(nil), a.CallArgs...)
					for i := range copy.CallArgs {
						copy.CallArgs[i].Literal = cloneWorkflowLiteral(copy.CallArgs[i].Literal)
					}
					selected := actions.NewRegistry()
					if err := selected.Register(&copy); err != nil {
						return err
					}
					p.actions[step.Action.Ref] = selected
					identities["action:"+step.Action.Ref] = &copy
				}
			case automations.StepTypeAutomation:
				if step.Automation == nil || step.Automation.Async {
					return fmt.Errorf("pipeline child workflows must be synchronous")
				}
				if err := visit(step.Automation.Name); err != nil {
					return err
				}
			case automations.StepTypeForEach:
				if step.ForEach == nil {
					return fmt.Errorf("pipeline workflow loop has no body")
				}
				if err := walk(step.ForEach.Do); err != nil {
					return err
				}
			case automations.StepTypeParallel:
				if step.Parallel == nil {
					return fmt.Errorf("pipeline workflow parallel has no branches")
				}
				if step.Parallel.Wait != "" && step.Parallel.Wait != "all" {
					return fmt.Errorf("pipeline workflow must wait for every parallel branch")
				}
				if err := walk(step.Parallel.Branches); err != nil {
					return err
				}
			case automations.StepTypeBlock:
				if step.Block == nil {
					return fmt.Errorf("pipeline workflow block has no body")
				}
				if err := walk(step.Block.Steps); err != nil {
					return err
				}
			default:
				return fmt.Errorf("pipeline workflow step kind %q is outside its run-scoped contract", step.Type)
			}
		}
		return nil
	}
	visit = func(n string) error {
		if visiting[n] {
			return fmt.Errorf("pipeline workflow recursion at %q", n)
		}
		if p.definitions[n] != nil {
			return nil
		}
		a, err := load(n)
		if err != nil {
			return err
		}
		if a == nil || !a.Template || !a.IsEnabled() || a.BeforeWrite != nil || a.IsScheduled() || a.IsEventTriggered() || a.JournalRequired || a.Mode != nil || a.Loop != nil {
			return fmt.Errorf("pipeline workflow %q is not an enabled callable automation", n)
		}
		visiting[n] = true
		if err := walk(a.Steps); err != nil {
			return err
		}
		delete(visiting, n)
		p.definitions[n] = a
		identities["automation:"+n] = a.DefinitionFingerprint(id.New())
		return nil
	}
	if err := visit(name); err != nil {
		return err
	}
	// Notification policy can be reached through a native step, so its pure
	// recipes are part of the immutable execution contract as well.
	for _, helper := range []string{
		"pipelineStageIncluded", "pipelinePackageSelection", "pipelinePackageStepSelection", "pipelineBucketIncluded",
		"pipelineNotificationCopy", "pipelineNotificationOutcome", "pipelineSARIFDelivery", "pipelineSecurityRemediation",
	} {
		if err := visit(helper); err != nil {
			return err
		}
	}
	p.fingerprint = string(id.New().MustFromMap(identities))
	dr.workflow = p
	return nil
}

func (dr *runDriver) selectStages(ctx context.Context, spec *pipelines.Spec, event pipelines.Event, mode pipelines.Mode, runKey string) (pipelines.StageSelection, error) {
	runCadence := ""
	if event == pipelines.EventSchedule {
		slot, ok := pipelines.ScheduledSlotFromRunKey(runKey)
		if !ok {
			return pipelines.StageSelection{}, fmt.Errorf("scheduled pipeline has no valid saved calendar slot")
		}
		var err error
		runCadence, err = pipelines.ScheduleCadence(slot)
		if err != nil {
			return pipelines.StageSelection{}, err
		}
	}
	usesPR, err := dr.stageUsesPullRequest()
	if err != nil {
		return pipelines.StageSelection{}, err
	}
	var pullRequest map[string]any
	if usesPR {
		pullRequest, err = dr.stagePullRequest(ctx)
		if err != nil {
			return pipelines.StageSelection{}, err
		}
	}
	selection := pipelines.StageSelection{Included: make([]string, 0, len(spec.Stages))}
	securityEnabled := dr.d.securitySettings(ctx).Enabled
	for _, stage := range spec.Stages {
		// Re-read at execution, rather than trusting the scheduler's earlier
		// answer. This also gates manual runs and custom installed policies.
		if stage.Security && (!securityEnabled || (event != pipelines.EventSchedule && event != pipelines.EventManual) || (event == pipelines.EventSchedule && runCadence != "weekly")) {
			continue
		}
		stageCadence := stage.Schedule
		if stageCadence == "" {
			stageCadence = spec.Schedule
		}
		if stageCadence == "" {
			stageCadence = "daily"
		}
		on := stage.On
		if on == nil {
			on = []string{}
		}
		args := map[string]any{
			"event": string(event), "mode": string(mode), "on": on,
			"runSchedule": runCadence, "stageSchedule": stageCadence,
		}
		if dr.workflow.snapshot != nil && dr.workflow.snapshot.PhaseEntry("pipelineStageIncluded") != "pipelineStageIncluded" {
			args["stage"], args["repository"], args["sha"], args["releaseTag"] = stage.Name, dr.run.Repository, dr.run.SHA, dr.run.ReleaseTag
		}
		if usesPR {
			args["pullRequest"] = maps.Clone(pullRequest)
			args["stage"], args["repository"], args["sha"], args["releaseTag"] = stage.Name, dr.run.Repository, dr.run.SHA, dr.run.ReleaseTag
		}
		value, err := dr.runPinnedWorkflow(ctx, "pipelineStageIncluded", args)
		if err != nil {
			return pipelines.StageSelection{}, err
		}
		included, reason, err := stageSelectionDecision(value)
		if err != nil {
			return pipelines.StageSelection{}, err
		}
		if err := dr.recordStageDecision(ctx, stage.Name, included, reason); err != nil {
			return pipelines.StageSelection{}, err
		}
		if included {
			selection.Included = append(selection.Included, stage.Name)
		}
	}
	return selection, nil
}

func (dr *runDriver) selectPackageCoverage(ctx context.Context, facts pipelines.SelectionFacts, mode pipelines.Mode) (pipelines.SelectionDecision, error) {
	changed := make([]any, 0, len(facts.Paths))
	for _, path := range facts.Paths {
		changed = append(changed, map[string]any{
			"path": path.Path, "baseName": path.BaseName, "repositoryPath": path.RepositoryPath,
			"vendored": path.Vendored, "configuredFull": path.ConfiguredFull,
			"declaredTestInput": path.DeclaredTestInput, "testInputEligible": path.TestInputEligible,
			"testInputUncertain": path.TestInputUncertain,
		})
	}
	value, err := dr.runPinnedWorkflow(ctx, "pipelinePackageSelection", map[string]any{
		"mode": string(mode), "known": facts.Known, "graphComplete": facts.GraphComplete, "changed": changed,
	})
	if err != nil {
		return pipelines.SelectionDecision{}, err
	}
	return packageSelectionDecision(value)
}

func packageSelectionDecision(value any) (pipelines.SelectionDecision, error) {
	result, ok := value.(map[string]any)
	if !ok {
		return pipelines.SelectionDecision{}, fmt.Errorf("pipeline package policy returned %T, want object", value)
	}
	full, ok := result["full"].(bool)
	if !ok {
		return pipelines.SelectionDecision{}, fmt.Errorf("pipeline package policy returned %T for full, want bool", result["full"])
	}
	reason, _ := result["reason"].(string)
	decision := pipelines.SelectionDecision{Full: full, Reason: reason}
	if raw, present := result["testInputs"]; present {
		list, ok := raw.([]any)
		if !ok {
			return pipelines.SelectionDecision{}, fmt.Errorf("pipeline package policy returned %T for testInputs, want array", raw)
		}
		for _, rawPath := range list {
			p, ok := rawPath.(string)
			if !ok {
				return pipelines.SelectionDecision{}, fmt.Errorf("pipeline package policy returned %T for test input, want string", rawPath)
			}
			decision.TestInputs = append(decision.TestInputs, p)
		}
	}
	return decision, nil
}

func (dr *runDriver) selectPackagePolicies(ctx context.Context, spec *pipelines.Spec, mode pipelines.Mode, affected pipelines.Selection) (map[string]pipelines.PackagePolicy, error) {
	policies := make(map[string]pipelines.PackagePolicy)
	for _, stage := range spec.Stages {
		for _, step := range stage.Steps {
			if step.Packages == "" {
				continue
			}
			value, err := dr.runPinnedWorkflow(ctx, "pipelinePackageStepSelection", map[string]any{
				"mode": string(mode), "packages": step.Packages, "selectionFull": affected.Full, "only": step.Only,
			})
			if err != nil {
				return nil, err
			}
			result, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("pipeline package-step policy returned %T, want object", value)
			}
			coverage, ok := result["coverage"].(string)
			if !ok {
				return nil, fmt.Errorf("pipeline package-step policy returned %T for coverage, want string", result["coverage"])
			}
			filter, ok := result["filter"].(string)
			if !ok {
				return nil, fmt.Errorf("pipeline package-step policy returned %T for filter, want string", result["filter"])
			}
			policies[pipelines.StepKey(stage.Name, step.Name)] = pipelines.PackagePolicy{Coverage: coverage, Filter: filter}
		}
	}
	return policies, nil
}

func (dr *runDriver) selectBuckets(ctx context.Context, spec *pipelines.Spec, mode pipelines.Mode, changed []string, known, selectionFull bool) (pipelines.BucketSelection, error) {
	selection := pipelines.BucketSelection{Included: make([]string, 0)}
	pathsValid := pipelines.RepositoryPathsValid(changed)
	if spec.Select == nil {
		return selection, nil
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Select.Buckets)) {
		matches, err := pipelines.AnyPathMatches(spec.Select.Buckets[name], changed)
		if err != nil {
			return pipelines.BucketSelection{}, fmt.Errorf("bucket %q: %w", name, err)
		}
		value, err := dr.runPinnedWorkflow(ctx, "pipelineBucketIncluded", map[string]any{
			"mode": string(mode), "known": known, "changedCount": len(changed), "selectionFull": selectionFull,
			"pathsValid": pathsValid, "matched": matches,
		})
		if err != nil {
			return pipelines.BucketSelection{}, err
		}
		included, ok := value.(bool)
		if !ok {
			return pipelines.BucketSelection{}, fmt.Errorf("pipeline bucket policy returned %T, want bool", value)
		}
		if included {
			selection.Included = append(selection.Included, name)
		}
	}
	return selection, nil
}

func (dr *runDriver) runPinnedWorkflow(ctx context.Context, name string, args map[string]any) (any, error) {
	return dr.runPinnedWorkflowWithOptions(ctx, name, args, workflowhost.Options{})
}

func (dr *runDriver) runPinnedWorkflowWithOptions(ctx context.Context, name string, args map[string]any, opts workflowhost.Options) (any, error) {
	if dr.workflow != nil && dr.workflow.snapshot != nil {
		return runPolicyPhase(ctx, dr.workflow.snapshot, name, args, opts)
	}
	if dr.workflow == nil || dr.workflow.definitions[name] == nil {
		return nil, fmt.Errorf("pipeline workflow %q was not pinned before selection", name)
	}
	opts.Load = func(want string) (*automations.Automation, error) {
		a := dr.workflow.definitions[want]
		if a == nil {
			return nil, fmt.Errorf("pipeline workflow %q was not pinned before execution", want)
		}
		return a, nil
	}
	return workflowhost.Run(ctx, name, args, opts)
}

func cloneWorkflowLiteral(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			out[key] = cloneWorkflowLiteral(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = cloneWorkflowLiteral(item)
		}
		return out
	default:
		// Authored literal leaves are scalar values.
		return value
	}
}

type pipelineWorkflowHost struct {
	dr       *runDriver
	slots    chan struct{}
	locks    map[string]*sync.Mutex
	byKey    map[string]*stepTrack
	registry *steps.Registry
}

// This value is never accepted from a caller or carried over a wire. The
// owning driver binds it after claiming the run; every write still fences the
// lease in the database. An ordinary builtin/action call has no such scope.
type pipelineWorkflowContextKey struct{}

func workflowCapability(name string) func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
	return func(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
		h, _ := ctx.Value(pipelineWorkflowContextKey{}).(*pipelineWorkflowHost)
		if h == nil {
			return nil, fmt.Errorf("pipeline workflow operation %s requires an active claimed run", name)
		}
		var value any
		var err error
		switch name {
		case "reportMergeGroupReview":
			value, err = h.reportMergeGroupReview(ctx, args)
		case "workflowFacts":
			value = h.facts()
		case "skipStep":
			value, err = h.skip(ctx, args)
		default:
			value, err = h.Invoke(ctx, "integration.pipelines."+name, args)
		}
		if err != nil {
			return nil, err
		}
		if payload, ok := value.(map[string]any); ok {
			return resultNode(payload), nil
		}
		return resultNode(map[string]any{}), nil
	}
}

func newPipelineWorkflowHost(dr *runDriver) *pipelineWorkflowHost {
	h := &pipelineWorkflowHost{dr: dr, slots: make(chan struct{}, maxConcurrentSteps), locks: map[string]*sync.Mutex{}, byKey: map[string]*stepTrack{}}
	for _, t := range dr.tracks {
		h.locks[t.step.Key] = &sync.Mutex{}
		h.byKey[t.step.Key] = t
	}
	h.registry = steps.NewRegistry()
	h.registry.Register(automations.StepTypeFunction, h)
	h.registry.Register(automations.StepTypeAction, h)
	return h
}

func (h *pipelineWorkflowHost) TriggerAutomation(ctx context.Context, name string) (*automations.AutomationExecution, error) {
	return h.TriggerAutomationWithArgs(ctx, name, nil)
}

func (h *pipelineWorkflowHost) TriggerAutomationWithArgs(ctx context.Context, name string, args map[string]any) (*automations.AutomationExecution, error) {
	a := h.dr.workflow.definitions[name]
	if a == nil {
		return nil, fmt.Errorf("pipeline workflow %q was not pinned before execution", name)
	}
	ctx = context.WithValue(ctx, pipelineWorkflowContextKey{}, h)
	return automations.ExecuteInScope(ctx, a, args, automations.ExecutorOptions{Logger: h.dr.log, StepRegistry: h.registry, AutomationTrigger: h})
}

func (h *pipelineWorkflowHost) Execute(ctx context.Context, step *automations.Step, sc *automations.StepContext) (*automations.StepResult, error) {
	if step.Type == automations.StepTypeAction && step.Action != nil {
		selected := h.dr.workflow.actions[step.Action.Ref]
		if selected == nil {
			return nil, fmt.Errorf("pipeline action %q was not pinned before execution", step.Action.Ref)
		}
		// Each reference has its own frozen selection: an explicitly pinned
		// version elsewhere cannot change a floating reference's resolution.
		executor := &steps.ActionExecutor{Registry: selected, Dispatcher: h}
		return executor.Execute(ctx, step, sc)
	}
	started := time.Now()
	if step.Function == nil {
		return nil, fmt.Errorf("pipeline runtime function is missing")
	}
	args, err := sc.Evaluator.ResolveV1Map(ctx, step.Function.Args)
	var value any
	if err == nil {
		switch step.Function.Name {
		case "pipelineReviewPullRequest":
			value, err = h.reviewPullRequest(ctx, args)
		case "pipelineReportMergeGroupReview":
			value, err = h.reportMergeGroupReview(ctx, args)
		case "pipelineWorkflowFacts":
			value = h.facts()
		case "pipelineSkipStep":
			value, err = h.skip(ctx, args)
		default:
			err = fmt.Errorf("pipeline runtime function %q is unavailable", step.Function.Name)
		}
	}
	result := &automations.StepResult{StepId: step.ID, StartedAt: started, CompletedAt: time.Now(), Status: "success", Result: value}
	if err != nil {
		result.Status = "failed"
		result.Error = err.Error()
	}
	return result, err
}

func (h *pipelineWorkflowHost) facts() map[string]any {
	states := []any{}
	for index, stage := range h.dr.stages {
		for _, t := range stage.tracks {
			s := t.snapshot()
			states = append(states, map[string]any{"key": t.step.Key, "stage": stage.name, "stageIndex": index, "status": string(s.Status), "kind": string(t.step.Kind), "runAfterFailure": t.step.RunAfterFailure})
		}
	}
	return map[string]any{"event": string(h.dr.run.Event), "stopped": h.dr.lease.isLost() || h.dr.lease.isCancelled() || h.dr.cleanupFailed.Load(), "steps": states}
}

func (h *pipelineWorkflowHost) skip(ctx context.Context, args map[string]any) (any, error) {
	key, code, reason := stringArg(args, "stepKey"), stringArg(args, "code"), stringArg(args, "reason")
	t := h.byKey[key]
	if t == nil {
		return nil, fmt.Errorf("step %q does not belong to this run", key)
	}
	// Workflow skips can never impersonate a carried successful receipt.
	if code != pipelines.CodeStageBlocked || reason == "" {
		return nil, fmt.Errorf("a workflow skip requires pipeline_stage_blocked and a reason")
	}
	h.locks[key].Lock()
	defer h.locks[key].Unlock()
	if !t.finished() && !h.dr.lease.isLost() && !h.dr.lease.isCancelled() && !h.dr.cleanupFailed.Load() {
		if !h.dr.settle(ctx, t, skipReceipt(code, reason)) {
			return nil, fmt.Errorf("pipeline skip receipt could not be confirmed")
		}
	}
	return map[string]any{"status": string(t.snapshot().Status)}, nil
}

func (h *pipelineWorkflowHost) Invoke(ctx context.Context, capability string, args map[string]any) (any, error) {
	if h.dr.lease.isLost() || h.dr.lease.isCancelled() || h.dr.cleanupFailed.Load() {
		return nil, nil
	}
	switch capability {
	case "integration.pipelines.reportProgress":
		h.dr.progress(ctx) // serialized with runStep's own (runDriver.progressMu)
		return nil, nil
	case "integration.pipelines.executeStep":
		key := stringArg(args, "stepKey")
		t := h.byKey[key]
		if t == nil {
			return nil, fmt.Errorf("step %q does not belong to this run", key)
		}
		h.locks[key].Lock()
		defer h.locks[key].Unlock()
		if t.finished() {
			return map[string]any{"status": string(t.snapshot().Status)}, nil
		}
		// A step waiting for a slot was never begun, so a drive that stops
		// admitting work (a stop, or a cleanup it could not confirm) leaves it for
		// the drive that carries the run on rather than wait for a slot to free.
		select {
		case h.slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-h.dr.lease.admitting:
			return nil, nil
		}
		defer func() { <-h.slots }()
		h.dr.runStep(ctx, t)
		if h.dr.journalFailed.Load() {
			return nil, fmt.Errorf("pipeline operation did not confirm its receipt")
		}
		// A cleanup failure stops admission but must not cancel the workflow's
		// sibling contexts: their completed receipts still need to be saved.
		// What had not been handed over when admission closed was taken back
		// (runStep), so the drain waits only for commands that had started.
		// steer refuses a verdict once every active branch has drained.
		return map[string]any{"status": string(t.snapshot().Status)}, nil
	default:
		return nil, fmt.Errorf("capability %q is outside this pipeline run", capability)
	}
}

func (dr *runDriver) execute(ctx context.Context) error {
	h := newPipelineWorkflowHost(dr)
	stages := []any{}
	for index, stage := range dr.stages {
		items := []any{}
		for _, t := range stage.tracks {
			items = append(items, map[string]any{"key": t.step.Key, "kind": string(t.step.Kind), "runAfterFailure": t.step.RunAfterFailure})
		}
		stages = append(stages, map[string]any{"name": stage.name, "stageIndex": index, "steps": items})
	}
	var err error
	if dr.workflow.snapshot != nil {
		ops := map[string]workflowhost.Operation{
			"pipelineReviewPullRequest":      h.reviewPullRequest,
			"pipelineReportMergeGroupReview": h.reportMergeGroupReview,
			"pipelineWorkflowFacts": func(_ context.Context, args map[string]any) (any, error) {
				if len(args) != 0 {
					return nil, fmt.Errorf("workflow facts accepts no arguments")
				}
				return h.facts(), nil
			},
			"pipelineSkipStep": h.skip,
			"integration.pipelines.executeStep": func(ctx context.Context, args map[string]any) (any, error) {
				return h.Invoke(ctx, "integration.pipelines.executeStep", args)
			},
			"integration.pipelines.reportProgress": func(ctx context.Context, args map[string]any) (any, error) {
				return h.Invoke(ctx, "integration.pipelines.reportProgress", args)
			},
		}
		_, err = runPolicyPhase(ctx, dr.workflow.snapshot, "runPipelineStages", map[string]any{"stages": stages}, workflowhost.Options{Operations: ops, Logger: dr.log, ConcurrentOperations: true})
	} else {
		_, err = h.TriggerAutomationWithArgs(ctx, dr.workflow.root, map[string]any{"stages": stages})
	}
	if dr.lease.isCancelled() {
		for _, t := range dr.tracks {
			if !t.finished() {
				dr.settle(ctx, t, cancelReceipt())
			}
		}
	}
	return err
}

func (dr *runDriver) workflowIdentity() string {
	if dr.workflow == nil {
		return ""
	}
	return dr.workflow.fingerprint
}

func modeForEvent(ctx context.Context, event pipelines.Event) (pipelines.Mode, error) {
	value, err := workflowhost.Run(ctx, "pipelineModeForEvent", map[string]any{"event": string(event)}, workflowhost.Options{})
	if err != nil {
		return "", err
	}
	mode, _ := value.(string)
	if mode != "" && mode != string(pipelines.ModeAffected) && mode != string(pipelines.ModeFull) {
		return "", fmt.Errorf("pipeline workflow selected unsupported mode %q", mode)
	}
	return pipelines.Mode(mode), nil
}

func versionForEvent(ctx context.Context, event pipelines.Event, sha, tag string) (string, error) {
	value, err := workflowhost.Run(ctx, "pipelineVersionForEvent", map[string]any{"eventName": string(event), "sha": sha, "tag": tag}, workflowhost.Options{})
	if err != nil {
		return "", err
	}
	version, ok := value.(string)
	if !ok || version == "" {
		return "", fmt.Errorf("pipeline workflow returned no version")
	}
	return version, nil
}
