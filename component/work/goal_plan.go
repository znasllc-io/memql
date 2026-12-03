package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const GoalExecutionReview = "goal-execution"
const GoalFirstUseDisclosure = "The harness can use all tools, data and connected machines that your account has permission to access. Review the plan and its effects before approving with your passkey. If the work needs a new action outside that plan, you will be asked to review the change."

// GoalPlan is the reviewed artifact. Every executable field of a run contributes
// to Revision. A resolved effect additionally binds its exact invocation inputs.
type GoalPlan struct {
	SourceVersion                   string         `json:"sourceVersion"`
	Version                         int            `json:"version"`
	ReviewType                      string         `json:"reviewType"`
	OwnerUserID                     string         `json:"ownerUserId"`
	GoalID                          string         `json:"goalId"`
	RunID                           string         `json:"runId"`
	PreDispatchStep                 string         `json:"preDispatchStep,omitempty"`
	StepKey                         string         `json:"stepKey,omitempty"`
	RerunRequestID                  string         `json:"rerunRequestId,omitempty"`
	Automation                      string         `json:"automation"`
	Statement                       string         `json:"statement"`
	Revision                        string         `json:"revision"`
	Steps                           []GoalPlanStep `json:"steps"`
	FirstUseDisclosure              string         `json:"firstUseDisclosure,omitempty"`
	FirstUseAcknowledgementRequired bool           `json:"firstUseAcknowledgementRequired"`
}

type GoalPlanStep struct {
	Title   string           `json:"title"`
	Effects []GoalPlanEffect `json:"effects"`
}

type GoalPlanEffect struct {
	Operation          string         `json:"operation"`
	Target             string         `json:"target"`
	Description        string         `json:"description"`
	Destructive        bool           `json:"destructive"`
	Binding            string         `json:"binding,omitempty"`
	ComputerPermission map[string]any `json:"computerPermission,omitempty"`
}

// GoalBinding hashes a canonical, typed JSON value. Inputs can contain keys
// and arbitrary user strings, so structural boundaries must be unambiguous.
func GoalBinding(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (p GoalPlan) Subject() (map[string]any, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	err = json.Unmarshal(b, &m)
	return m, err
}

func (e GoalPlanEffect) Validate() error {
	if e.Operation == "" || e.Target == "" || e.Description == "" {
		return fmt.Errorf("a plan effect needs an operation, a specific target and a description")
	}
	if e.Binding == "" && len(e.ComputerPermission) != 0 {
		return nil
	}
	if len(e.Binding) != sha256.Size*2 {
		return fmt.Errorf("a resolved plan effect needs an exact operation binding")
	}
	if _, err := hex.DecodeString(e.Binding); err != nil {
		return fmt.Errorf("invalid goal effect binding")
	}
	return nil
}

func (p GoalPlan) Covers(effect GoalPlanEffect) bool {
	if effect.Validate() != nil {
		return false
	}
	for _, step := range p.Steps {
		for _, item := range step.Effects {
			if item.Operation != effect.Operation || item.Target != effect.Target || item.Binding != effect.Binding || item.Destructive != effect.Destructive {
				continue
			}
			a, err := GoalBinding(item.ComputerPermission)
			if err != nil {
				continue
			}
			b, err := GoalBinding(effect.ComputerPermission)
			if err == nil && a == b {
				return true
			}
		}
	}
	return false
}

// ApprovalID preserves ordinary checkpoint identity for running steps. Intake
// is parked before any step starts and therefore has no step receipt to await.
func (p GoalPlan) ApprovalID(hash string) string {
	id := HumanQuestionID(p.RunID, p.StepKey, ApprovalKindPlanReview, hash, p.RerunRequestID)
	if p.StepKey == "" {
		return "goal-start-" + strings.TrimPrefix(id, "question-")
	}
	return id
}

func IsGoalStartApproval(id string) bool {
	digest, ok := strings.CutPrefix(id, "goal-start-")
	if !ok || len(digest) != 32 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

type goalPreDispatchKey struct{}

// WithGoalPreDispatch marks only the check before entering one named operation.
// Never pass its returned context into the implementation of that operation.
func WithGoalPreDispatch(ctx context.Context, call string) context.Context {
	return context.WithValue(ctx, goalPreDispatchKey{}, call)
}
func GoalPreDispatch(ctx context.Context) string {
	call, _ := ctx.Value(goalPreDispatchKey{}).(string)
	return call
}
