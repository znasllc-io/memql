//go:build agent

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/automations"
	stepimpl "github.com/znasllc-io/memql/component/automations/steps"
	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/id"
)

// Inspect the same private bundle and installed templates the executor loads.
// A work title or an LLM's projected effects are not a source of authority.
func (a *App) inspectGoalTemplate(ctx context.Context, owner, runID string, row map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
	j, err := automations.LoadRunJournal(ctx, a.engine, runID)
	if err != nil {
		return "", nil, false, err
	}
	if j.OwnerUserId != owner && strings.TrimPrefix(j.OwnerUserId, "v1:identity:user:") != strings.TrimPrefix(owner, "v1:identity:user:") {
		return "", nil, false, fmt.Errorf("work: the template belongs to a different person")
	}
	t, err := loadWorkTemplate(ctx, a.engine, a.automationLoader, j)
	if err != nil {
		return "", nil, false, err
	}
	return a.describeGoalTemplate(ctx, t, row)
}

func (a *App) describeGoalTemplate(ctx context.Context, t *workTemplate, row map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
	if t.registry != nil {
		owner, _ := row["ownerUserId"].(string)
		ctx = memql.ContextWithAuthoredExecution(ctx, owner, t.registry)
	}
	versions := map[string]string{}
	var steps []workstate.GoalPlanStep
	seen := map[string]bool{}
	quick := true
	asked := false
	vars, _ := row["variables"].(map[string]any)
	if vars == nil {
		vars, _ = row["input"].(map[string]any)
	}
	var walk func([]*automations.Step) error
	var inspect func(*automations.Automation) error
	inspect = func(auto *automations.Automation) error {
		if auto == nil {
			return fmt.Errorf("work: missing plan automation")
		}
		binding, err := workstate.GoalBinding(vars)
		if err != nil {
			return err
		}
		invocation := auto.Name + "@" + binding
		if seen[invocation] {
			return nil
		}
		seen[invocation] = true
		if len(seen) > 512 {
			return fmt.Errorf("work: too many dependencies to review the complete goal")
		}
		versions[auto.Name] = auto.DefinitionFingerprint(id.NewUntracked())
		return walk(auto.Steps)
	}
	walk = func(list []*automations.Step) error {
		for _, s := range list {
			if s == nil {
				return fmt.Errorf("work: empty plan step")
			}
			title := s.Name
			if title == "" {
				title = s.ID
			}
			var effect workstate.GoalPlanEffect
			switch {
			case s.Function != nil:
				f := s.Function
				target := f.Name
				executor := ""
				fn := a.engine.GoalFunction(ctx, target)
				if fn != nil {
					target, executor = memql.BuiltinConstructKey(fn), fn.Executor
					digest, err := workstate.GoalBinding(map[string]any{"source": fn.ExprSource, "mutation": fn.MutationTemplate, "logic": fn.LogicBody, "executor": executor})
					if err != nil {
						return err
					}
					versions["function:"+target] = digest
				}
				args, known := bindGoalValue(f.Args, vars)
				if known {
					values := args.(map[string]any)
					var e workstate.GoalPlanEffect
					var err error
					if f.Kind == "mutation" && fn != nil && fn.MutationTemplate != nil {
						e, err = memql.GoalMutationEffect(fn, values)
					} else if f.Kind == "builtin" || f.Kind == "mutation" {
						e, err = workstate.GoalOperationEffect(f.Kind, target, values)
					} else {
						e = workstate.GoalPlanEffect{Operation: f.Kind, Target: target, Description: "Call the named " + f.Kind + "."}
					}
					if err == nil {
						if machine, ok := a.planMachineEffect(ctx, row, target, values); ok {
							steps = append(steps, workstate.GoalPlanStep{Title: title, Effects: []workstate.GoalPlanEffect{machine}})
						}
					}
					if err != nil {
						return err
					}
					effect = e
				} else {
					effect = workstate.GoalPlanEffect{Operation: f.Kind, Target: target, Description: "The step computes its arguments while it runs. Any newly resolved change must be reviewed.", Destructive: possibleDestructiveGoalOperation(f.Name)}
				}
				switch executor {
				case "integration.agents.invokePrompt":
					asked = true
				case "workViewerContext", "workReviewReply":
				default:
					quick = false
				}
			case s.Automation != nil:
				quick = false
				effect = workstate.GoalPlanEffect{Operation: "automation", Target: s.Automation.Name, Description: "Run the named workflow under the same plan and owner."}
				steps = append(steps, workstate.GoalPlanStep{Title: title, Effects: []workstate.GoalPlanEffect{effect}})
				child := t.members[s.Automation.Name]
				if t.prepared != nil {
					var err error
					child, err = t.prepared.Automation(s.Automation.Name)
					if err != nil {
						return err
					}
				}
				if child == nil {
					var err error
					child, err = a.automationLoader.LoadByName(s.Automation.Name)
					if err != nil {
						return err
					}
				}
				// Derive each child's own input from the reviewed invocation.
				// Unresolved values remain unbound and cannot authorize effects.
				outer := vars
				input, known := bindGoalValue(s.Automation.Args, vars)
				vars = nil
				if known {
					vars, _ = input.(map[string]any)
				}
				err := inspect(child)
				vars = outer
				if err != nil {
					return err
				}
				continue
			case s.Action != nil:
				quick = false
				effect = workstate.GoalPlanEffect{Operation: "action", Target: s.Action.Ref, Description: "Resolve this action against an owner-authorized connector. Ambient agent filesystem, shell and network access cannot execute under this plan.", Destructive: possibleDestructiveGoalOperation(s.Action.Ref)}
				if values, known := bindGoalValue(s.Action.Args, vars); known {
					cap, args, err := stepimpl.GoalActionCapability(s.Action.Ref, values.(map[string]any))
					if err != nil {
						return err
					}
					if cap != "" {
						e, err := a.engine.GoalToolEffect(ctx, cap, args)
						if err != nil {
							effect.Description = "This connector is currently unavailable under the caller's or destination's access policy."
						}
						if err == nil && e != nil {
							effect = *e
						}
					}
				}
			case s.Event != nil:
				quick = false
				effect = workstate.GoalPlanEffect{Operation: "publish", Target: s.Event.Topic, Description: "Direct cluster event publication has no owner-scoped permission contract. This step needs an authorized connector before it can execute."}
			default:
				if s.Type != automations.StepTypeReturn && s.Type != automations.StepTypeExpression {
					quick = false
				}
			}
			if effect.Operation != "" {
				if len(steps) >= 4096 {
					return fmt.Errorf("work: plan exceeds the reviewable step limit")
				}
				steps = append(steps, workstate.GoalPlanStep{Title: title, Effects: []workstate.GoalPlanEffect{effect}})
			}
			if s.ForEach != nil {
				if err := walk(s.ForEach.Do); err != nil {
					return err
				}
			}
			if s.Block != nil {
				if err := walk(s.Block.Steps); err != nil {
					return err
				}
			}
			if s.Parallel != nil {
				if err := walk(s.Parallel.Branches); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := inspect(t.automation); err != nil {
		return "", nil, false, err
	}
	classification, _ := row["classification"].(map[string]any)
	proposed, err := a.inspectGoalProposals(ctx, row, classification["plannedOperations"])
	if err != nil {
		return "", nil, false, err
	}
	if len(proposed) > 0 {
		steps = append(steps, workstate.GoalPlanStep{Title: "Planned operations", Effects: proposed})
	}
	fingerprint, err := workstate.GoalBinding(map[string]any{"definitions": versions, "engineVersion": a.Version, "proposals": classification["plannedOperations"]})
	// Only native conversational compilation stamps this annotation. Checking
	// the executed closure also excludes catalog templates and extra tool steps.
	version, _ := row["templateVersion"].(string)
	conversation := quick && asked && len(proposed) == 0 && classification["conversationOnly"] == true && version != ""
	return fingerprint, steps, conversation, err
}

func possibleDestructiveGoalOperation(name string) bool {
	n := strings.ToLower(name)
	for _, v := range []string{"delete", "remove", "revoke", "erase", "drop", "purge", "truncate", "destroy", "overwrite", "reset", "exec", "shell"} {
		if strings.Contains(n, v) {
			return true
		}
	}
	return false
}

// The compiler writes literal JSON or a single $expr leaf. Resolve only exact
// references to a known input; any computed expression stays outside the grant.
func bindGoalValue(value any, vars map[string]any) (any, bool) {
	switch x := value.(type) {
	case *automations.ExprLeaf:
		if x == nil {
			return nil, false
		}
		return bindGoalArgument(x.Node, vars)
	case map[string]any:
		if exp, ok := x["$expr"]; ok {
			source, ok := exp.(string)
			if !ok || len(x) != 1 {
				return nil, false
			}
			node, err := parser.ParseV1Expression(source)
			if err != nil {
				return nil, false
			}
			return bindGoalArgument(node, vars)
		}
		m := make(map[string]any, len(x))
		for k, v := range x {
			resolved, ok := bindGoalValue(v, vars)
			if !ok {
				return nil, false
			}
			m[k] = resolved
		}
		return m, true
	case []any:
		values := make([]any, len(x))
		for n, v := range x {
			r, ok := bindGoalValue(v, vars)
			if !ok {
				return nil, false
			}
			values[n] = r
		}
		return values, true
	default:
		return value, true
	}
}

// Use the same parsed member access the executor will evaluate. Other roots,
// nested paths and computed expressions need their resolved effect reviewed.
func bindGoalArgument(node ast.ExpressionNode, vars map[string]any) (any, bool) {
	member, ok := node.(*ast.MemberExpr)
	if !ok || member.Optional {
		return nil, false
	}
	root, ok := member.Object.(*ast.IdentExpr)
	if !ok || root.Name != "args" {
		return nil, false
	}
	value, found := vars[member.Field]
	return value, found
}

func (a *App) planMachineEffect(ctx context.Context, row map[string]any, name string, args map[string]any) (workstate.GoalPlanEffect, bool) {
	var operation map[string]any
	switch name[strings.LastIndexByte(name, '.')+1:] {
	case "agentworkerDispatchHost", "workerHost":
		operation = map[string]any{"tool": "workerHost", "action": args["action"], "args": args["args"]}
	case "agentworkerRequestScope", "requestComputerUseScope":
		operation, _ = args["operation"].(map[string]any)
	default:
		return workstate.GoalPlanEffect{}, false
	}
	if operation == nil {
		return workstate.GoalPlanEffect{}, false
	}
	labels := map[string]string{}
	if raw, ok := args["requireLabels"].(map[string]any); ok {
		for k, v := range raw {
			str, ok := v.(string)
			if !ok {
				return workstate.GoalPlanEffect{}, false
			}
			labels[k] = str
		}
	}
	owner, _ := row["ownerUserId"].(string)
	w := a.lookupWorkIntegration()
	if w == nil {
		return workstate.GoalPlanEffect{}, false
	}
	e, err := w.PrepareGoalMachineEffect(ctx, owner, operation, labels)
	return e, err == nil
}

// Only the executor resolves a planner hint to a catalog operation or an
// enrolled machine. An unresolved hint can describe work but grants no access.
func (a *App) inspectGoalProposals(ctx context.Context, row map[string]any, raw any) ([]workstate.GoalPlanEffect, error) {
	if raw == nil {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var proposals []workstate.GoalProposal
	if err := json.Unmarshal(data, &proposals); err != nil {
		return nil, err
	}
	if len(proposals) > 32 {
		return nil, fmt.Errorf("work: too many planned operations")
	}
	var effects []workstate.GoalPlanEffect
	for _, p := range proposals {
		if !p.Valid() {
			continue
		}
		if p.Operation == "builtin" || p.Operation == "mutation" {
			registered, err := a.engine.Functions().Get(p.Target)
			if err != nil || registered == nil || registered.ServerOnly || !registered.Enabled || registered.FunctionKind != p.Operation || memql.BuiltinConstructKey(registered) != p.Target {
				continue
			}
			args := map[string]any{}
			for k, v := range p.Identifiers {
				args[k] = v
			}
			var e workstate.GoalPlanEffect
			if p.Operation == "mutation" {
				e, err = memql.GoalMutationEffect(registered, args)
			} else {
				e, err = workstate.GoalOperationEffect(p.Operation, p.Target, args)
			}
			if err != nil {
				return nil, err
			}
			effects = append(effects, e)
			continue
		}
		operation := p.MachineOperation()
		effect := workstate.GoalPlanEffect{Operation: p.Operation, Target: p.Target, Description: "The exact machine and operation must be resolved before this step can run.", Destructive: p.Operation == "deleteFile"}
		if support := a.lookupWorkIntegration(); support != nil && operation != nil {
			owner, _ := row["ownerUserId"].(string)
			if e, err := support.PrepareGoalMachineEffect(ctx, owner, operation, nil); err == nil {
				effect = e
			}
		}
		effects = append(effects, effect)
	}
	return effects, nil
}
