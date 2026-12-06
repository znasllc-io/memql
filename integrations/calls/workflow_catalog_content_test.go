package calls

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// The shelves the built-in catalog is filed under, in the order a library shows
// them. A category is an open label in the contract; the catalog keeps to these.
var workflowCatalogCategories = []string{
	"Meetings",
	"Workshops and decisions",
	"Presentations and events",
	"Interviews and hiring",
	"Learning and coaching",
	"Reviews and demos",
	"Support and service",
	"Care and check-ins",
	"Security and monitoring",
	"Focus and community",
}

func workflowCatalogLatest(t *testing.T) []callrules.WorkflowDefinition {
	t.Helper()
	catalog, err := workflowCatalog()
	require.NoError(t, err)
	newest := map[string]int{}
	for _, d := range catalog {
		newest[d.ID] = max(newest[d.ID], d.Version)
	}
	out := []callrules.WorkflowDefinition{}
	for _, d := range catalog {
		if d.Version == newest[d.ID] {
			out = append(out, d)
		}
	}
	return out
}

// The loader answers one refusal for the whole catalog. This names the record and
// the rule, so a bad built-in is found by reading the failure.
func TestWorkflowCatalogEveryDefinitionValidatesByName(t *testing.T) {
	var definitions []callrules.WorkflowDefinition
	require.NoError(t, json.Unmarshal(workflowCatalogJSON, &definitions))
	versions := map[string][]int{}
	for _, d := range definitions {
		key := fmt.Sprintf("%s:%d", d.ID, d.Version)
		require.NotContains(t, versions[d.ID], d.Version, "%s appears twice", key)
		versions[d.ID] = append(versions[d.ID], d.Version)
		require.Equal(t, "published", d.Status, key)
		require.Empty(t, callrules.ValidateWorkflow(d), key)
	}
	for id, found := range versions {
		slices.Sort(found)
		for i, version := range found {
			require.Equal(t, i+1, version, "%s skips a version: a booking may pin any earlier one", id)
		}
	}
}

// A person finds a skill by its shelf, and an agent reads the same field, so the
// current version of every built-in is filed under one of the catalog's shelves.
func TestWorkflowCatalogCurrentVersionsAreFiledUnderAShelf(t *testing.T) {
	shelves := map[string]int{}
	for _, d := range workflowCatalogLatest(t) {
		require.Contains(t, workflowCatalogCategories, d.Category, "%s v%d", d.ID, d.Version)
		shelves[d.Category]++
	}
	for _, shelf := range workflowCatalogCategories {
		require.GreaterOrEqual(t, shelves[shelf], 3, "%s is nearly empty", shelf)
	}
	// A library lists the current versions in the file's order, so the file keeps a
	// shelf's skills together and the shelves in the order above.
	catalog, err := workflowCatalog()
	require.NoError(t, err)
	newest := map[string]int{}
	for _, d := range catalog {
		newest[d.ID] = max(newest[d.ID], d.Version)
	}
	order := []string{}
	for _, d := range catalog {
		if d.Version == newest[d.ID] && !slices.Contains(order, d.Category) {
			order = append(order, d.Category)
		}
	}
	require.Equal(t, workflowCatalogCategories, order)
	previous := ""
	closed := map[string]bool{}
	for _, d := range catalog {
		if d.Version != newest[d.ID] {
			continue
		}
		if d.Category != previous {
			require.False(t, closed[d.Category], "%s is split in the file", d.Category)
			closed[previous] = true
			previous = d.Category
		}
	}
}

// The catalog is also the worked examples of the graph vocabulary: between them
// the current versions use every step type and every kind of gate a person can
// author. The exception is the step that mutes a speaker and continues. It has no
// way forward while that speaker has no microphone published, so a built-in using
// it could strand a facilitator; built-ins carry the same act as the option a
// facilitator arms on a timed turn.
func TestCameraWatchSkillsPublishV2BesideTheirApprovedV1(t *testing.T) {
	catalog, err := workflowCatalog()
	require.NoError(t, err)
	versions := map[string][]callrules.WorkflowDefinition{}
	for _, definition := range catalog {
		versions[definition.ID] = append(versions[definition.ID], definition)
	}
	for _, id := range []string{"watch-shift", "camera-patrol", "alarm-check"} {
		records := versions[id]
		require.Len(t, records, 2, id)
		require.Equal(t, 1, records[0].Version)
		require.Equal(t, 2, records[1].Version)
		current := records[1]
		require.Empty(t, callrules.ValidateWorkflow(current))
		require.Contains(t, current.Instructions, "callkey_view")
		require.Contains(t, current.Instructions, "callkey_frame")
		require.Contains(t, current.Instructions, "callkey_notify")
		require.Contains(t, current.Instructions, "renew")
	}
}

func TestWorkflowCatalogCurrentVersionsUseTheWholeVocabulary(t *testing.T) {
	used := map[string]bool{}
	for _, d := range workflowCatalogLatest(t) {
		if d.AudienceJoinsMuted {
			used["guests start muted"] = true
		}
		if len(d.Resources) > 1 {
			used["several sources"] = true
		}
		if len(d.Materials) > 0 {
			used["materials"] = true
		}
		if len(d.Inputs) > 0 {
			used["inputs"] = true
		}
		if len(d.Outputs) > 0 {
			used["outputs"] = true
		}
		if len(d.Languages) > 0 {
			used["languages"] = true
		}
		for _, node := range d.Nodes {
			used["step "+node.Type] = true
			require.Nil(t, node.Effect, "%s v%d: see this test's comment", d.ID, d.Version)
			if node.Visibility == "host" {
				used["hosts-only step"] = true
			}
			if node.OnTimeout != "" {
				used["timed mute"] = true
			}
			if node.Condition != nil {
				used["observed "+node.Condition.Test] = true
			} else if node.Type == "condition" {
				used["facilitator's decision"] = true
				if len(callrules.WorkflowNext(d, node.ID)) > 2 {
					used["decision with three answers"] = true
				}
			}
			if node.Readiness != nil {
				used["waiting period"] = true
				if node.Readiness.FallbackNodeID != "" {
					used["approved alternative"] = true
				}
			}
			if node.Requirements.Video {
				used["camera requirement"] = true
			}
			if node.Requirements.ScreenShare {
				used["screen share requirement"] = true
			}
			if node.Requirements.SupervisorRoleID != "" {
				used["supervisor requirement"] = true
			}
			if len(node.Requirements.ResourceIDs) > 0 {
				used["source requirement"] = true
			}
			if node.Parallel != nil && len(node.Parallel.Branches) > 2 {
				used["three parallel groups"] = true
			}
		}
	}
	for _, feature := range []string{
		"step readiness", "step instruction", "step turn", "step discussion", "step presentation", "step acknowledgment",
		"step condition", "step handoff", "step repeat", "step parallel", "step finish",
		"hosts-only step", "timed mute", "observed screen_shared", "observed camera_published", "facilitator's decision",
		"decision with three answers", "waiting period", "approved alternative", "camera requirement",
		"screen share requirement", "supervisor requirement", "source requirement", "several sources",
		"three parallel groups", "guests start muted", "materials", "inputs", "outputs", "languages",
	} {
		require.True(t, used[feature], "no current built-in uses: %s", feature)
	}
	require.False(t, used["step effect"])
}

// Each current version says what the people in its call may signal, so a room
// never falls back to a default for a built-in: a meeting offers a hand and a
// vote, an interview offers no hand at all, a watch offers a way to mark the
// moment. Between them the versions offer the whole vocabulary, and an earlier
// version, which says nothing, still means the raised hand alone.
func TestWorkflowCatalogCurrentVersionsDeclareTheirSignals(t *testing.T) {
	offered := map[string]int{}
	withoutHand, nothing := 0, 0
	for _, d := range workflowCatalogLatest(t) {
		name := fmt.Sprintf("%s:%d", d.ID, d.Version)
		require.NotNil(t, d.Signals, name+" declares its signals, even when it offers none")
		signals := callrules.WorkflowSignals(d)
		require.Equal(t, d.Signals, signals, name)
		for _, id := range signals {
			offered[id]++
		}
		if !slices.Contains(signals, callrules.SignalHand) {
			withoutHand++
		}
		if len(signals) == 0 {
			nothing++
		}
		// A signals menu is read in a moment, during a call.
		require.LessOrEqual(t, len(signals), 6, name+" offers a short list")
	}
	for _, id := range callrules.WorkflowSignalIDs {
		require.Positive(t, offered[id], "no built-in offers "+id)
	}
	require.Positive(t, withoutHand, "the hand is a choice, and some skills leave it out")
	require.Positive(t, nothing, "a skill can offer nothing")

	catalog, err := workflowCatalog()
	require.NoError(t, err)
	earlier := 0
	for _, d := range catalog {
		if d.Signals == nil {
			earlier++
			require.Equal(t, []string{callrules.SignalHand}, callrules.WorkflowSignals(d), fmt.Sprintf("%s:%d", d.ID, d.Version))
		}
	}
	require.Equal(t, 25, earlier, "the versions published before signals keep saying nothing")
}

// A step's name has two lines in the diagram and one in the call's side panel, and
// a session has to fit a call somebody can afford to stay in.
func TestWorkflowCatalogCurrentVersionsFitThePlayerAndTheDiagram(t *testing.T) {
	for _, d := range workflowCatalogLatest(t) {
		key := fmt.Sprintf("%s v%d", d.ID, d.Version)
		require.LessOrEqual(t, len(d.Nodes), 16, key)
		require.LessOrEqual(t, utf8.RuneCountInString(d.Title), 32, key)
		require.NotEmpty(t, d.Description, key)
		require.LessOrEqual(t, utf8.RuneCountInString(d.Description), 160, key)
		simulation := callrules.SimulateWorkflow(d)
		require.Positive(t, simulation.MaximumSeconds, key)
		require.LessOrEqual(t, simulation.MaximumSeconds, int64(2*60*60), key)
		for i, node := range d.Nodes {
			require.LessOrEqual(t, utf8.RuneCountInString(node.Label), 44, "%s step %s", key, node.ID)
			require.NotNil(t, node.Position, "%s step %s", key, node.ID)
			if node.Type != "finish" && node.Type != "repeat" && node.Type != "parallel" {
				require.NotEmpty(t, node.Instructions, "%s step %s says nothing", key, node.ID)
			}
			for _, other := range d.Nodes[:i] {
				dx, dy := node.Position.X-other.Position.X, node.Position.Y-other.Position.Y
				require.False(t, dx > -200 && dx < 200 && dy > -100 && dy < 100, "%s steps %s and %s overlap in the diagram", key, other.ID, node.ID)
			}
		}
	}
}
