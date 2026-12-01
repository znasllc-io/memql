package calls

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// WorkflowDefinition is declarative session guidance, never executable server code.
// A published version is pinned into each run; visual positions have no authority.
type WorkflowDefinition struct {
	ID                 string                 `json:"id"`
	Version            int                    `json:"version"`
	Revision           int64                  `json:"revision"`
	Status             string                 `json:"status"`
	Title              string                 `json:"title"`
	Description        string                 `json:"description"`
	Instructions       string                 `json:"instructions"`
	AudienceJoinsMuted bool                   `json:"audienceJoinsMuted,omitempty"`
	RequiresInsights   bool                   `json:"requiresInsights"`
	Roles              []WorkflowRole         `json:"roles"`
	Nodes              []WorkflowNode         `json:"nodes"`
	Edges              []WorkflowEdge         `json:"edges"`
	EntryNodeID        string                 `json:"entryNodeId"`
	Resources          []WorkflowResourceSlot `json:"resources,omitempty"`
	Languages          []string               `json:"languages,omitempty"`
	Materials          []WorkflowMaterial     `json:"materials,omitempty"`
	Inputs             []WorkflowField        `json:"inputs,omitempty"`
	Outputs            []WorkflowField        `json:"outputs,omitempty"`

	// RequiresAdultVerification is declared the way RequiresInsights is: the
	// author's half of the skill's age-check requirement. The structural half,
	// and the effective answer every response reports in this field, is
	// WorkflowNeedsAdultVerification. Omitted when false, so a definition
	// without it serializes exactly as it did before the field existed.
	RequiresAdultVerification bool `json:"requiresAdultVerification,omitempty"`
	// Category is a shelf label for finding a skill, the same for a person's
	// library and an agent's catalog read. It carries no authority and selects
	// no behavior: nothing in the runtime reads it.
	Category string `json:"category,omitempty"`
	// Signals names what the people in a call running this skill may signal
	// without speaking, from the closed vocabulary in signals.go. Absent means
	// the raised hand alone, which is what every earlier version offers; an
	// empty list offers nothing, so the tag is omitzero and not omitempty.
	Signals []string `json:"signals,omitzero"`
}
type WorkflowRole struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Required bool   `json:"required,omitempty"`
}
type WorkflowPosition struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}
type WorkflowRequirements struct {
	ResourceIDs      []string `json:"resourceIds,omitempty"`
	Video            bool     `json:"video,omitempty"`
	ScreenShare      bool     `json:"screenShare,omitempty"`
	SupervisorRoleID string   `json:"supervisorRoleId,omitempty"`
	Acknowledgment   bool     `json:"acknowledgment,omitempty"`
}
type WorkflowConditionSpec struct {
	Test      string `json:"test"`
	YesNodeID string `json:"yesNodeId"`
	NoNodeID  string `json:"noNodeId"`
}

type WorkflowNode struct {
	Condition       *WorkflowConditionSpec `json:"condition,omitempty"`
	OnTimeout       string                 `json:"onTimeout,omitempty"`
	Readiness       *WorkflowReadinessSpec `json:"readiness,omitempty"`
	Parallel        *WorkflowParallelSpec  `json:"parallel,omitempty"`
	Effect          *WorkflowEffectSpec    `json:"effect,omitempty"`
	Repeat          *WorkflowRepeatSpec    `json:"repeat,omitempty"`
	ID              string                 `json:"id"`
	Type            string                 `json:"type"`
	Label           string                 `json:"label"`
	Instructions    string                 `json:"instructions,omitempty"`
	Visibility      string                 `json:"visibility"`
	RoleID          string                 `json:"roleId,omitempty"`
	DurationSeconds int64                  `json:"durationSeconds,omitempty"`
	Requirements    WorkflowRequirements   `json:"requirements,omitempty"`
	Position        *WorkflowPosition      `json:"position,omitempty"`
}
type WorkflowEffectSpec struct {
	Action string `json:"action"`
}
type WorkflowEdge struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Target string `json:"target"`
	Label  string `json:"label,omitempty"`
}
type WorkflowIssue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}
type WorkflowSimulation struct {
	MaximumVisits  int      `json:"maximumVisits"`
	NodeIDs        []string `json:"nodeIds"`
	MaximumSeconds int64    `json:"maximumSeconds"`
	Notes          []string `json:"notes"`
}
type WorkflowBinding struct {
	HostFacilitates  bool                           `json:"hostFacilitates,omitempty"`
	ResourceBindings map[string]WorkflowResourceRef `json:"resourceBindings,omitempty"`
	BookingID        string                         `json:"bookingId"`
	SkillID          string                         `json:"skillId"`
	Version          int                            `json:"version"`
	Revision         int64                          `json:"revision"`
	Bindings         map[string]string              `json:"bindings"`
}

type WorkflowParticipant struct {
	SeatID      string `json:"seatId"`
	DisplayName string `json:"displayName"`
	Kind        string `json:"kind"`
}

type WorkflowFacilitation struct {
	SeatID        string                `json:"seatId"`
	DisplayName   string                `json:"displayName"`
	Kind          string                `json:"kind"`
	Revision      int64                 `json:"revision"`
	IsFacilitator bool                  `json:"isFacilitator"`
	CanAssign     bool                  `json:"canAssign"`
	Candidates    []WorkflowParticipant `json:"candidates,omitempty"`
	Participants  []WorkflowParticipant `json:"participants,omitempty"`
}

type WorkflowRequest struct {
	FacilitatorSeatID            string                         `json:"facilitatorSeatId,omitempty"`
	ExpectedFacilitationRevision int64                          `json:"expectedFacilitationRevision,omitempty"`
	ResourceBindings             map[string]WorkflowResourceRef `json:"resourceBindings,omitempty"`
	BranchID                     string                         `json:"branchId,omitempty"`
	BranchVisitID                string                         `json:"branchVisitId,omitempty"`
	Presentation                 *PresentationRequest           `json:"presentation,omitempty"`
	Observation                  *ObservationRequest            `json:"observation,omitempty"`
	Question                     *QuestionRequest               `json:"question,omitempty"`
	BookingID                    string                         `json:"bookingId,omitempty"`
	Action                       string                         `json:"action"`
	Definition                   *WorkflowDefinition            `json:"definition,omitempty"`
	SkillID                      string                         `json:"skillId,omitempty"`
	Version                      int                            `json:"version,omitempty"`
	RunID                        string                         `json:"runId,omitempty"`
	ExpectedRevision             int64                          `json:"expectedRevision,omitempty"`
	ExpectedEpoch                int64                          `json:"expectedEpoch,omitempty"`
	IdempotencyKey               string                         `json:"idempotencyKey,omitempty"`
	NodeID                       string                         `json:"nodeId,omitempty"`
	Seconds                      int64                          `json:"seconds,omitempty"`
	Bindings                     map[string]string              `json:"bindings,omitempty"`
	Acknowledged                 bool                           `json:"acknowledged,omitempty"`
}
type WorkflowEvent struct {
	ParallelVisitID string    `json:"parallelVisitId,omitempty"`
	BranchID        string    `json:"branchId,omitempty"`
	ID              string    `json:"id"`
	Sequence        int64     `json:"sequence"`
	At              time.Time `json:"at"`
	Type            string    `json:"type"`
	NodeID          string    `json:"nodeId"`
	VisitID         string    `json:"visitId"`
	Message         string    `json:"message"`
	Visibility      string    `json:"visibility"`
	RoleID          string    `json:"roleId,omitempty"`
}
type WorkflowVisit struct {
	Outcome         string `json:"outcome,omitempty"`
	Action          string `json:"action,omitempty"`
	ParallelVisitID string `json:"parallelVisitId,omitempty"`
	BranchID        string `json:"branchId,omitempty"`
	RepeatVisitID   string `json:"repeatVisitId,omitempty"`
	RepeatIteration int    `json:"repeatIteration,omitempty"`
	NodeID          string `json:"nodeId"`
	VisitID         string `json:"visitId"`
	ElapsedSeconds  int64  `json:"elapsedSeconds"`
}

// WorkflowEffect is a receipt, not a claim that cancellation undid media changes.
type WorkflowEffect struct {
	OperationID string `json:"operationId"`
	Action      string `json:"action"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
}
type WorkflowRun struct {
	TurnTimerEndsAt          *time.Time                         `json:"turnTimerEndsAt,omitempty"`
	FeaturedResourceIdentity string                             `json:"featuredResourceIdentity,omitempty"`
	ResourceBindings         map[string]WorkflowResourceBinding `json:"resourceBindings,omitempty"`
	PreviousRunExit          *WorkflowRunExit                   `json:"previousRunExit,omitempty"`
	Readiness                *WorkflowReadinessWait             `json:"readiness,omitempty"`
	Parallel                 *WorkflowParallelProgress          `json:"parallel,omitempty"`
	Repeat                   *WorkflowRepeatProgress            `json:"repeat,omitempty"`
	SeekableNodeIDs          []string                           `json:"seekableNodeIds"`
	Effect                   *WorkflowEffect                    `json:"effect,omitempty"`
	ID                       string                             `json:"id"`
	RoomID                   string                             `json:"roomId"`
	DefinitionID             string                             `json:"definitionId"`
	DefinitionVersion        int                                `json:"definitionVersion"`
	Definition               WorkflowDefinition                 `json:"definition"`
	Revision                 int64                              `json:"revision"`
	ControlEpoch             int64                              `json:"controlEpoch"`
	Status                   string                             `json:"status"`
	NodeID                   string                             `json:"nodeId"`
	VisitID                  string                             `json:"visitId"`
	VisitNumber              int64                              `json:"visitNumber"`
	StartedAt                time.Time                          `json:"startedAt"`
	AnchorAt                 time.Time                          `json:"anchorAt"`
	ElapsedSeconds           int64                              `json:"elapsedSeconds"`
	DurationSeconds          int64                              `json:"durationSeconds"`
	OvertimeSeconds          int64                              `json:"overtimeSeconds"`
	Bindings                 map[string]string                  `json:"bindings"`
	AcknowledgedSeatIDs      []string                           `json:"acknowledgedSeatIds"`
	Hold                     string                             `json:"hold"`
	Blockers                 []string                           `json:"blockers"`
	AllowedActions           []string                           `json:"allowedActions"`
	Events                   []WorkflowEvent                    `json:"events"`
	History                  []WorkflowVisit                    `json:"history"`
	ServerNow                time.Time                          `json:"serverNow"`
}
type WorkflowResult struct {
	Facilitation       *WorkflowFacilitation    `json:"facilitation,omitempty"`
	ResourceOptions    []WorkflowResourceOption `json:"resourceOptions,omitempty"`
	Presentation       *PresentationStatus      `json:"presentation,omitempty"`
	Observations       *Observations            `json:"observations,omitempty"`
	ObservationReceipt *ObservationReceipt      `json:"observationReceipt,omitempty"`
	Questions          *Questions               `json:"questions,omitempty"`
	QuestionReceipt    *QuestionReceipt         `json:"questionReceipt,omitempty"`
	Effect             *WorkflowEffect          `json:"effect,omitempty"`
	Binding            *WorkflowBinding         `json:"binding,omitempty"`
	Catalog            []WorkflowDefinition     `json:"catalog,omitempty"`
	Definitions        []WorkflowDefinition     `json:"definitions,omitempty"`
	Definition         *WorkflowDefinition      `json:"definition,omitempty"`
	Issues             []WorkflowIssue          `json:"issues,omitempty"`
	Simulation         *WorkflowSimulation      `json:"simulation,omitempty"`
	Run                *WorkflowRun             `json:"run,omitempty"`
	ServerNow          time.Time                `json:"serverNow"`
}

var workflowID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,79}$`)

func ValidWorkflowID(v string) bool { return workflowID.MatchString(v) }

// ValidateWorkflow admits a finite DAG of supported, bounded primitives. Unsupported
// analysis/effects/loops are refusals, not a promise of unimplemented automation.
func ValidateWorkflow(d WorkflowDefinition) []WorkflowIssue {
	issues := []WorkflowIssue{}
	add := func(path, code, msg string) { issues = append(issues, WorkflowIssue{path, code, msg}) }
	if !ValidWorkflowID(d.ID) {
		add("id", "invalid_id", "Use a bounded stable skill identifier.")
	}
	if strings.TrimSpace(d.Title) == "" || len(d.Title) > 120 {
		add("title", "invalid_title", "A title of at most 120 bytes is required.")
	}
	if !d.RequiresInsights {
		add("requiresInsights", "insights_required", "Skills always require Insights.")
	}
	if len(d.Description) > 4000 || len(d.Instructions) > 16000 {
		add("instructions", "too_large", "Instructions exceed their bound.")
	}
	if len(d.Roles) > 16 || len(d.Nodes) == 0 || len(d.Nodes) > 64 || len(d.Edges) > 128 {
		add("nodes", "graph_limit", "Use 1–64 nodes, at most 16 roles and 128 edges.")
		return issues
	}
	raw, _ := json.Marshal(d)
	if len(raw) > 128<<10 {
		add("definition", "too_large", "The definition exceeds 128 KiB.")
	}
	roles := map[string]bool{}
	for i, r := range d.Roles {
		if !ValidWorkflowID(r.ID) || roles[r.ID] || r.Label == "" || len(r.Label) > 120 {
			add(fmt.Sprintf("roles.%d", i), "invalid_role", "Roles need unique IDs and bounded labels.")
		}
		roles[r.ID] = true
	}
	nodes := map[string]WorkflowNode{}
	for i, n := range d.Nodes {
		path := fmt.Sprintf("nodes.%d", i)
		if !ValidWorkflowID(n.ID) {
			add(path, "invalid_id", "Node identifier is invalid.")
		}
		if _, ok := nodes[n.ID]; ok {
			add(path, "duplicate_node", "Node identifiers must be unique.")
		}
		nodes[n.ID] = n
		switch n.Type {
		case "readiness", "instruction", "turn", "discussion", "presentation", "acknowledgment", "condition", "handoff", "repeat", "parallel", "effect", "finish":
		default:
			add(path, "unsupported_node", "This node type has no implemented runtime capability.")
		}
		if n.Type == "effect" {
			if n.Effect == nil || n.Effect.Action != "end_turn_mute" || n.RoleID == "" || n.DurationSeconds != 0 {
				add(path, "invalid_effect", "An effect explicitly mutes the assigned role's microphone and continues; no timer or arbitrary effect is supported.")
			}
		} else if n.Effect != nil {
			add(path, "invalid_effect", "Only an effect node may declare its closed effect action.")
		}
		if n.Repeat != nil && n.Type != "repeat" {
			add(path, "invalid_repeat", "Repeat settings belong only to a repeat controller.")
		}
		if n.Label == "" || len(n.Label) > 120 || len(n.Instructions) > 8000 {
			add(path, "invalid_content", "Node label/instructions exceed their bounds.")
		}
		if n.Visibility != "all" && n.Visibility != "host" && n.Visibility != "role" {
			add(path, "invalid_visibility", "Visibility must be all, host or role.")
		}
		if n.RoleID != "" && !roles[n.RoleID] || n.Visibility == "role" && n.RoleID == "" {
			add(path, "unknown_role", "The node must reference a declared role.")
		}
		if n.Requirements.SupervisorRoleID != "" && !roles[n.Requirements.SupervisorRoleID] {
			add(path, "unknown_supervisor", "Declare the supervisor role first.")
		}
		if n.DurationSeconds < 0 || n.DurationSeconds > 14400 {
			add(path, "invalid_duration", "Step time must be between zero and four hours.")
		}
	}
	if _, ok := nodes[d.EntryNodeID]; !ok {
		add("entryNodeId", "missing_entry", "Choose an existing entry node.")
	}
	edges := map[string]bool{}
	out := map[string][]string{}
	ins := map[string]int{}
	for i, e := range d.Edges {
		path := fmt.Sprintf("edges.%d", i)
		if !ValidWorkflowID(e.ID) || edges[e.ID] {
			add(path, "duplicate_edge", "Edges need unique bounded IDs.")
		}
		edges[e.ID] = true
		_, a := nodes[e.Source]
		_, b := nodes[e.Target]
		if !a || !b {
			add(path, "missing_node", "Edge endpoints must exist.")
		}
		out[e.Source] = append(out[e.Source], e.Target)
		ins[e.Target]++
	}
	for id, n := range nodes {
		if c := n.Condition; c != nil {
			targets := WorkflowOrdinaryNext(d, id)
			if n.Type != "condition" || n.Readiness != nil || c.Test != "screen_shared" && c.Test != "camera_published" || c.YesNodeID == c.NoNodeID || len(targets) != 2 || !slices.Contains(targets, c.YesNodeID) || !slices.Contains(targets, c.NoNodeID) {
				add("nodes."+id+".condition", "invalid_observed_condition", "An observed decision checks a camera or screen share and selects one of two distinct connected steps.")
			}
		}
		if n.OnTimeout != "" && (n.OnTimeout != "end_turn_mute" || n.Type != "turn" || n.RoleID == "" || n.DurationSeconds <= 0 || len(out[id]) != 1) {
			add("nodes."+id+".onTimeout", "invalid_turn_timeout", "A timed microphone handoff needs a positive duration, an assigned speaker, and one next step.")
		}
		if n.Type == "finish" && len(out[id]) != 0 {
			add("nodes."+id, "finish_has_edges", "Finish nodes have no outgoing edges.")
		}
		if n.Type != "finish" && len(out[id]) == 0 {
			add("nodes."+id, "missing_finish", "Every path must reach a finish node.")
		}
		if n.Type != "condition" && n.Type != "parallel" && len(WorkflowOrdinaryNext(d, id)) > 1 {
			add("nodes."+id, "ambiguous_branch", "Multiple successors require an explicit condition node.")
		}
	}
	color := map[string]int{}
	var visit func(string)
	visit = func(id string) {
		if color[id] == 1 {
			add("edges", "cycle", "Loops require a bounded runtime capability and are not supported.")
			return
		}
		if color[id] == 2 {
			return
		}
		color[id] = 1
		for _, next := range out[id] {
			visit(next)
		}
		color[id] = 2
	}
	visit(d.EntryNodeID)
	for id := range nodes {
		if color[id] == 0 {
			add("nodes."+id, "unreachable", "All nodes must be reachable from the entry.")
		}
	}
	issues = append(issues, workflowMetadataIssues(d)...)
	issues = append(issues, workflowSignalIssues(d)...)
	issues = append(issues, workflowResourceIssues(d)...)
	issues = append(issues, workflowReadinessIssues(d)...)
	if len(issues) == 0 {
		repeats, found := workflowBuildRepeats(d, workflowRepeatSpecs(d))
		issues = append(issues, found...)
		_, parallelIssues := workflowBuildParallels(d, workflowParallelSpecs(d))
		issues = append(issues, parallelIssues...)
		if len(issues) == 0 {
			issues = append(issues, workflowRepeatBounds(d, repeats)...)
		}
	}
	return issues
}

// WorkflowNeedsAdultVerification is a skill's effective age-check requirement:
// running it, or pinning it to a booking, needs the responsible account's
// completed adult verification rather than the 18+ declaration ordinary hosting
// takes. It is the owner's rule for skills (memql-callkey
// docs/design/2026-11-29-age-check-scope.md, decisions 4 and 5): the author's
// RequiresAdultVerification field, or a structure that needs a verified host
// whatever the field says. A step with a supervisor role needs a verified adult
// in that role, and the account running the skill answers for that
// supervision; a declared source slot, or a step naming source slots, brings an
// external source into the call, and external sources keep the check. The
// structural half cannot be switched off, so clearing the field never drops the
// check. The answer is computed from the definition every time it is asked: a
// stored definition written before the field existed answers the same.
func WorkflowNeedsAdultVerification(d WorkflowDefinition) bool {
	if d.RequiresAdultVerification || len(d.Resources) > 0 {
		return true
	}
	for _, n := range d.Nodes {
		if n.Requirements.SupervisorRoleID != "" || len(n.Requirements.ResourceIDs) > 0 {
			return true
		}
	}
	return false
}

// WithEffectiveAdultVerification returns d with RequiresAdultVerification set
// to its effective value and nothing else changed. Every response that returns
// a definition reports this copy, and a save or publish stores it. Catalog
// definitions and already stored ones are copied on read, never rewritten.
func WithEffectiveAdultVerification(d WorkflowDefinition) WorkflowDefinition {
	d.RequiresAdultVerification = WorkflowNeedsAdultVerification(d)
	return d
}
func WorkflowNodeByID(d WorkflowDefinition, id string) (WorkflowNode, bool) {
	for _, n := range d.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return WorkflowNode{}, false
}
func WorkflowNext(d WorkflowDefinition, id string) []string {
	out := []string{}
	for _, e := range d.Edges {
		if e.Source == id {
			out = append(out, e.Target)
		}
	}
	return out
}
func SimulateWorkflow(d WorkflowDefinition) WorkflowSimulation {
	out := WorkflowSimulation{NodeIDs: []string{}, Notes: []string{"Dry run only; no media actions, charges or participant acknowledgments are performed.", "Timers are advisory. Pausing guidance does not pause call billing."}}
	if len(ValidateWorkflow(d)) != 0 {
		out.Notes = append(out.Notes, "Fix validation issues before simulating this workflow.")
		return out
	}
	plan := workflowPlan(d, WorkflowRepeatRegions(d))
	out.MaximumSeconds, out.MaximumVisits, out.NodeIDs = plan.seconds, plan.visits, plan.nodes
	if len(WorkflowRepeatRegions(d)) > 0 {
		out.Notes = append(out.Notes, "Repeat bodies run the declared finite number of rounds. Each round needs fresh acknowledgments; navigation never replays an effect.")
	}
	if len(WorkflowParallelRegions(d)) > 0 {
		out.Notes = append(out.Notes, "Parallel branches join only after all finish. Planned time uses the longest branch; planned visits include every branch. Branch effects and nested regions are unavailable.")
	}
	out.Notes = append(out.Notes, "This example follows one longest planned route from the first step to finish. Conditions still require a choice during the session. Finish completes immediately and adds no planned time.")
	return out
}
func WorkflowElapsed(r WorkflowRun, now time.Time) int64 {
	v := r.ElapsedSeconds
	if r.Status == "running" && !r.AnchorAt.IsZero() && now.After(r.AnchorAt) {
		v += int64(now.Sub(r.AnchorAt) / time.Second)
	}
	return v
}
