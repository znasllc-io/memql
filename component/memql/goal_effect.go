package memql

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

// Reviewed operations remain subject to the executor's own permission checks.
// This interface lets every node use the same durable grant, without importing
// an integration into the engine which hosts it.
type goalEffectReviewer interface {
	ReviewGoalEffect(context.Context, string, string, work.GoalPlanEffect) (string, error)
}

type dynamicGoalActionKey struct{}

func withDynamicGoalAction(ctx context.Context) context.Context {
	run, ok := common.RunFromContext(ctx)
	if !ok || !run.IsRun() || run.GoalId == "" {
		return ctx
	}
	return context.WithValue(ctx, dynamicGoalActionKey{}, true)
}

func dynamicGoalAction(ctx context.Context) bool {
	v, _ := ctx.Value(dynamicGoalActionKey{}).(bool)
	return v
}

func (e *MemQLEngine) reviewDynamicGoalAction(ctx context.Context, operation, target string, args map[string]any) error {
	if !dynamicGoalAction(ctx) {
		return nil
	}
	effect, err := work.GoalOperationEffect(operation, target, args)
	if err != nil {
		return err
	}
	return e.reviewResolvedGoalEffect(ctx, effect)
}

// GoalMutationEffect uses the compiled write operation, including a keyed
// insert which can supersede an existing graph row. A neutral function name
// cannot conceal the write semantics from the person signing the plan.
func GoalMutationEffect(fn *Function, args map[string]any) (work.GoalPlanEffect, error) {
	if fn == nil || fn.MutationTemplate == nil {
		return work.GoalPlanEffect{}, fmt.Errorf("work: a compiled mutation is required")
	}
	t := fn.MutationTemplate
	effect, err := work.GoalOperationEffect("mutation", BuiltinConstructKey(fn), args)
	if err != nil {
		return effect, err
	}
	effect.Binding, err = work.GoalBinding(map[string]any{"argumentBinding": effect.Binding, "concept": t.Concept, "kind": t.Kind, "explicitId": t.IDTemplate != nil})
	if err != nil {
		return effect, err
	}
	switch {
	case t.Kind == ast.MutationKindUpdate:
		effect.Destructive = true
		effect.Description += ". Updates " + t.Concept + " and can replace existing values."
	case t.IDTemplate != nil:
		effect.Destructive = true
		effect.Description += ". Writes a full " + t.Concept + " record at the specified ID and can supersede an existing record."
	default:
		effect.Description += ". Inserts a " + t.Concept + " record."
	}
	return effect, nil
}

func (e *MemQLEngine) reviewResolvedGoalEffect(ctx context.Context, effect work.GoalPlanEffect) error {
	run, _ := common.RunFromContext(ctx)
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" || BareShortId(ac.UserId) != BareShortId(run.OwnerUserId) {
		return fmt.Errorf("work: goal action needs its owner's current credentials")
	}
	if e.goalEffectReviewer == nil {
		return fmt.Errorf("work: goal approval service is unavailable")
	}
	// Looking up or creating the human review can itself journal work. Those
	// writes are consequences of parking, never model-selected operations.
	checkCtx := context.WithValue(ctx, dynamicGoalActionKey{}, false)
	id, err := e.goalEffectReviewer.ReviewGoalEffect(checkCtx, run.OwnerUserId, run.RunId, effect)
	if err != nil {
		return err
	}
	if id != "" {
		return &work.HumanWait{ApprovalID: id}
	}
	return nil
}

// These wrappers either delegate to a more precise checked executor (including
// the actual enrolled Fleet machine), ask the person a question, or read the
// engine's catalog. A general integration executor is reviewed by default.
func goalBuiltinDelegatesOrReads(executor string) bool {
	if CheckBuiltinPreview(executor) == nil {
		return true
	}
	switch executor {
	case "integration.agents.runAgentTurn", "integration.agents.invokePrompt", "integration.agents.requestUserFeedback", "workSourceContext", "workReviewReply",
		"workExecute", "workCapabilities", "workNavigate", "workSearchConversations", "workRecallMemory", "recallWorkHistory", "workViewerContext",
		"integration.work.skillCatalog", "integration.work.skillCatalogPage", "integration.work.skillCatalogEntry", "integration.work.consultKnowledge",
		"integration.agentworker.status",
		"integration.agentworker.dispatchHost", "integration.agentworker.dispatchComputer", "integration.agentworker.listWorkers",
		"integration.agentworker.requestScope", "integration.work.requestUserFeedback":
		return true
	}
	return false
}

func rawGoalMutationEffect(m MutationNode) (work.GoalPlanEffect, error) {
	kind := string(m.Kind)
	if kind == "" {
		kind = "insert"
	}
	e, err := work.GoalOperationEffect("graph "+kind, m.Concept, map[string]any{"recordId": m.ID, "write": m})
	if err != nil {
		return e, err
	}
	if kind == "update" || m.ID != "" {
		e.Destructive = true
		e.Description += ". Writing this record can replace existing data."
	}
	return e, nil
}
