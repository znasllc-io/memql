package memql

import (
	"context"
	"fmt"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

type reviewedGoalExecutionKey struct{}

// WithReviewedGoalExecution marks the execution of an owned human goal after
// Work's native admission. Keep this separate from a tool-call context so
// graph journaling, compilation, and internal approval writes stay independent.
func WithReviewedGoalExecution(ctx context.Context) context.Context {
	return context.WithValue(ctx, reviewedGoalExecutionKey{}, true)
}

func UnderReviewedGoalExecution(ctx context.Context) bool {
	v, _ := ctx.Value(reviewedGoalExecutionKey{}).(bool)
	return v
}

// Authored calls use the same effect gate as model-selected calls after
// argument expressions and person-supplied overrides have resolved.
func AuthoredGoalFunctionContext(ctx context.Context) context.Context {
	if UnderReviewedGoalExecution(ctx) {
		return withDynamicGoalAction(ctx)
	}
	return ctx
}

// GoalFunction resolves the same core-first, owner-private function as Execute.
func (e *MemQLEngine) GoalFunction(ctx context.Context, name string) *Function {
	if e == nil {
		return nil
	}
	if e.functions != nil {
		if fn, ok := e.functions.Lookup(name); ok {
			return fn
		}
	}
	scoped, ok := ctx.Value(authoredExecutionKey{}).(authoredExecution)
	ac, _ := auth.AccessFromContext(ctx)
	if !ok || scoped.registry == nil || ac == nil || ac.UserId != scoped.owner {
		return nil
	}
	for _, kind := range []string{"mutation", "logic", "query"} {
		if c, ok := scoped.registry.Resolve(scoped.owner, kind, name); ok {
			fn, _ := c.Compiled.(*Function)
			return fn
		}
	}
	return nil
}

// PreflightGoalFunction can mint a before-dispatch receipt. It runs before
// the callee and does not hand the marker or an authorization to the callee.
func (e *MemQLEngine) PreflightGoalFunction(ctx context.Context, name, call string, args map[string]any) error {
	if !UnderReviewedGoalExecution(ctx) {
		return nil
	}
	fn := e.GoalFunction(ctx, name)
	if fn == nil {
		return nil
	}
	var effect work.GoalPlanEffect
	var err error
	if fn.MutationTemplate != nil {
		effect, err = GoalMutationEffect(fn, args)
	} else if fn.IsBuiltin() && !goalBuiltinDelegatesOrReads(fn.Executor) {
		effect, err = work.GoalOperationEffect("builtin", BuiltinConstructKey(fn), args)
	} else {
		return nil
	}
	if err != nil {
		return err
	}
	return e.reviewResolvedGoalEffect(work.WithGoalPreDispatch(ctx, call), effect)
}

func (e *MemQLEngine) GoalPreDispatchResume(ctx context.Context, call string, req CheckpointResumeRequest) (bool, error) {
	if !UnderReviewedGoalExecution(ctx) {
		return false, nil
	}
	run, ok := common.RunFromContext(ctx)
	ac, _ := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" || BareShortId(ac.UserId) != BareShortId(run.OwnerUserId) || BareShortId(run.RunId) != BareShortId(req.RunID) || run.GoalId == "" || run.Mode == common.RunModeReplay || run.RerunRequestId != req.RerunRequestID {
		return false, nil
	}
	verifier, ok := e.goalEffectReviewer.(interface {
		VerifyGoalPreDispatchResume(context.Context, string, string, string, string, string, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return verifier.VerifyGoalPreDispatchResume(ctx, run.OwnerUserId, run.RunId, req.ApprovalID, req.StepKey, req.RerunRequestID, call)
}

// GoalToolEffect resolves a single function or webhook handler from the same
// catalog the executing dispatcher reads. A compound handler has no blanket grant.
func (e *MemQLEngine) GoalToolEffect(ctx context.Context, name string, args map[string]any) (*work.GoalPlanEffect, error) {
	if e == nil || e.tools == nil {
		return nil, nil
	}
	tool, err := e.tools.Get(name)
	if err != nil || tool == nil || tool.Handler == nil {
		return nil, nil
	}
	if err := e.ToolCallRefusal(ctx, tool); err != nil {
		return nil, err
	}
	bound := applyToolDefaults(ctx, tool, args, common.ToolDefaultsFromContext(ctx))
	if err := e.validateToolArgs(tool, bound); err != nil {
		return nil, err
	}
	var effect work.GoalPlanEffect
	switch tool.Handler.Type {
	case "webhook":
		_, values, err := prepareGoalWebhook(ctx, tool.Name, tool.Handler, bound)
		if err != nil {
			return nil, err
		}
		if err := e.validateWebhookHost(values["url"].(string)); err != nil {
			return nil, err
		}
		effect, err = work.GoalOperationEffect("webhook", tool.Name, values)
		return &effect, err
	case "function":
		fn := e.GoalFunction(ctx, tool.Handler.FunctionName)
		if fn == nil {
			return nil, nil
		}
		if fn.MutationTemplate != nil {
			effect, err = GoalMutationEffect(fn, bound)
		} else if fn.IsBuiltin() && !goalBuiltinDelegatesOrReads(fn.Executor) {
			effect, err = work.GoalOperationEffect("builtin", BuiltinConstructKey(fn), bound)
		} else {
			return nil, nil
		}
	default:
		return nil, nil
	}
	return &effect, err
}

func (e *MemQLEngine) PreflightGoalTool(ctx context.Context, name, call string, args map[string]any) error {
	if !UnderReviewedGoalExecution(ctx) {
		return nil
	}
	if e.tools == nil {
		return fmt.Errorf("goal connector registry unavailable")
	}
	tool, err := e.tools.Get(name)
	if err != nil || tool == nil {
		return fmt.Errorf("goal connector is unavailable")
	}
	effect, err := e.GoalToolEffect(ctx, name, args)
	if err != nil || effect == nil {
		return err
	}
	return e.reviewResolvedGoalEffect(work.WithGoalPreDispatch(ctx, call), *effect)
}
