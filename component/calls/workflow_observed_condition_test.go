package calls

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestObservedConditionContract(t *testing.T) {
	base := func() WorkflowDefinition {
		return WorkflowDefinition{ID: "check", Title: "Check", RequiresInsights: true, EntryNodeID: "ready", Nodes: []WorkflowNode{
			{ID: "ready", Type: "condition", Label: "Is a camera on?", Visibility: "all", Condition: &WorkflowConditionSpec{Test: "camera_published", YesNodeID: "yes", NoNodeID: "no"}},
			{ID: "yes", Type: "finish", Label: "Visible", Visibility: "all"}, {ID: "no", Type: "finish", Label: "Missing", Visibility: "all"}},
			Edges: []WorkflowEdge{{ID: "ready-yes", Source: "ready", Target: "yes"}, {ID: "ready-no", Source: "ready", Target: "no"}}}
	}
	require.Empty(t, ValidateWorkflow(base()))
	for name, mutate := range map[string]func(*WorkflowDefinition){
		"wrong type":     func(d *WorkflowDefinition) { d.Nodes[0].Type = "instruction" },
		"unknown probe":  func(d *WorkflowDefinition) { d.Nodes[0].Condition.Test = "microphone_enabled" },
		"same target":    func(d *WorkflowDefinition) { d.Nodes[0].Condition.NoNodeID = "yes" },
		"missing target": func(d *WorkflowDefinition) { d.Nodes[0].Condition.YesNodeID = "missing" },
		"extra edge": func(d *WorkflowDefinition) {
			d.Edges = append(d.Edges, WorkflowEdge{ID: "duplicate-choice", Source: "ready", Target: "yes"})
		},
		"readiness fallback": func(d *WorkflowDefinition) { d.Nodes[0].Readiness = &WorkflowReadinessSpec{FallbackNodeID: "no"} },
	} {
		t.Run(name, func(t *testing.T) { d := base(); mutate(&d); require.NotEmpty(t, ValidateWorkflow(d)) })
	}
}
