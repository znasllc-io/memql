package knowledge

// train_specialist.go -- training a knowledge domain's corpus, as a builtin a
// work run can call (memql#5051).
//
// # What this replaces
//
// Training used to be a Plan and a dispatcher. `agent_loop_training_mint.go`
// minted a `v1:planner:plan` with `kind: "trainSpecialist"`;
// `train_specialist_dispatch.go` subscribed to
// `graph.node.created/updated.v1:planner:plan`, filtered on that kind, claimed
// the row and ran the Trainer's tool loop; `refresh_cron.go` re-minted on a
// cadence and on a stale signal.
//
// The claim-off-a-graph-event pattern is the part the issue said to reconsider
// rather than port, and reconsidering it removes it: a work run is dispatched
// by the spine already (memql#5054), so the mint sites open a goal naming the
// `trainSpecialist` template and the run carries it. That deletes a
// subscription, a claim and a status machine per dispatcher.
//
// The dispatcher's claim was also an IN-PROCESS map under a mutex, which
// arbitrates within one pod and not at all between two -- so at two planner
// replicas one training Plan ran twice. The run dispatcher's claim is
// Postgres-backed.
//
// # Why it lives here
//
// Training writes knowledge chunks into a knowledge domain, and this package
// already owns the domain, the chunk writers and `embedDomainItems` -- the
// template's sibling. `integrations/planner` registers no capabilities at all
// and is largely retired by memql#5052.
//
// # Who may call it
//
// A person holding `execute app:training/seed`, or the engine's own training
// run (owner decision 2026-12-08). mayTrain says why that is judged here rather
// than by an annotation; train_specialist_gate_test.go holds both halves.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/znasllc-io/memql/integrations/knowledge/seeddata"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	work "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

// trainingSeedPart is the part a person holds to seed a knowledge domain's
// corpus or train it by hand (owner decision 2026-12-08). seedDomainContent
// and seedAllDomainContent declare it with @requiresCapability; trainSpecialist
// asks for it in mayTrain. dsl/rbac/seeds.memql gives it to the owner role.
const trainingSeedPart = "app:training/seed"

// trainSpecialistTemplate is the @template automation both of the engine's
// training paths open (dsl/knowledge/automations.memql; integrations/work
// training.go names the same one).
const trainSpecialistTemplate = "trainSpecialist"

// trainingOpenedByCadence is the triggeredBy of the run the refresh cadence
// opens, written by the knowledgeOpenRefreshWorkflow recipe
// (dsl/knowledge/automations.memql). train_specialist_gate_test.go runs that
// recipe and holds the run it opens to mayTrain, so the two cannot drift.
const trainingOpenedByCadence = "refresh.cadence"

// maxExistingCorpusChunks caps how many existing chunks the Trainer is handed
// in mode='refresh'. It reads summaries to decide what is stale; a full dump
// would blow the context budget on a large domain. Each chunk's text is
// truncated too.
const (
	maxExistingCorpusChunks  = 40
	existingCorpusTextMaxLen = 600
)

// trainerEngine is the bounded-tool-loop seam.
//
// Declared here and resolved by type assertion off the engine rather than
// added to memql.IntegrationEngineAccess, which is the pattern
// work_compile_adapter.go uses for its own optional seams. That is not
// fastidiousness: IntegrationEngineAccess is shared by every integration in
// the tree, and the method it would gain runs a bounded LLM TOOL LOOP. Adding
// it there hands every integration a model-call primitive, which is exactly
// the surface docs/public/ai/llm-cost-control.md exists to keep small.
type trainerEngine interface {
	InvokeAIChatWithFilteredTools(ctx context.Context, templateId string, data map[string]any, toolNames []string) (string, error)
}

// handleTrainSpecialist runs the Trainer Agent's bounded tool loop over one
// knowledge domain.
//
// SYNCHRONOUS, and that is not a downgrade: the asynchrony belongs to the RUN.
// The caller is a work step, and the run it belongs to is already the
// background -- a second layer here would be a run waiting on something it
// could not journal.
//
// The tool loop performs its own writes (writeKnowledgeChunk /
// markChunkSuperseded route to their mutations); the returned text is the
// Trainer's summary.
func (i *Integration) handleTrainSpecialist(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if i == nil || i.engine == nil {
		return nil, fmt.Errorf("trainSpecialist: engine not configured")
	}
	te, ok := i.engine.(trainerEngine)
	if !ok {
		// NAMED rather than silently skipped. A build without the tool loop
		// linked cannot train, and reporting success for a run that trained
		// nothing is the shape of failure this whole epic is about.
		return nil, fmt.Errorf("trainSpecialist: this build has no bounded tool loop, so the Trainer cannot run here")
	}

	domainId := strings.TrimSpace(stringArg(args, "domainId"))
	if domainId == "" {
		return nil, fmt.Errorf("trainSpecialist: domainId is required")
	}
	specialistId := strings.TrimSpace(stringArg(args, "specialistId"))
	topic := strings.TrimSpace(stringArg(args, "topic"))
	mode := strings.TrimSpace(stringArg(args, "mode"))
	if mode == "" {
		mode = "initial"
	}
	if err := i.mayTrain(ctx, domainId, specialistId, topic, mode); err != nil {
		return nil, err
	}

	result, err := workflowhost.Run(ctx, "knowledgeTrainWorkflow", map[string]any{
		"domainId": domainId, "specialistId": specialistId, "topic": topic, "mode": mode, "partitionId": stringArg(args, "partition"),
	}, workflowhost.Options{Logger: i.Logger, Operations: map[string]workflowhost.Operation{
		"knowledgeTrainingSpecialist": func(ctx context.Context, _ map[string]any) (any, error) {
			return i.loadSpecialist(ctx, specialistId), nil
		},
		"knowledgeTrainingCorpus": func(ctx context.Context, _ map[string]any) (any, error) {
			rows := i.loadExistingCorpus(ctx, domainId)
			if rows == nil {
				rows = []map[string]any{}
			}
			return rows, nil
		},
		"knowledgeTrainingTurn": func(ctx context.Context, a map[string]any) (any, error) {
			data, _ := a["data"].(map[string]any)
			out, err := te.InvokeAIChatWithFilteredTools(ctx, stringArg(a, "prompt"), data, toStringSlice(a["tools"]))
			if err != nil {
				return nil, fmt.Errorf("trainSpecialist: trainerAgent tool loop: %w", err)
			}
			return out, nil
		},
		"knowledgeTrainingReset": func(ctx context.Context, _ map[string]any) (any, error) {
			i.resetStaleAfterRefresh(ctx, domainId)
			return nil, nil
		},
	}})
	if err != nil {
		return nil, err
	}
	summary, _ := result.(string)

	payload, err := json.Marshal(map[string]any{
		"domainId":     domainId,
		"specialistId": specialistId,
		"topic":        topic,
		"mode":         mode,
		"summary":      summary,
	})
	if err != nil {
		return nil, fmt.Errorf("trainSpecialist: marshal result: %w", err)
	}
	return []memorynodes.MemoryNode{{
		ID:        "trainSpecialist-result:" + domainId,
		Concept:   "v1:knowledge:result",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}}, nil
}

// mayTrain decides whether this call may run the Trainer, before anything is
// read or spent (owner decision 2026-12-08). Three callers may:
//
//   - internal origin: trusted server code stamped for one call, which the
//     capability gates do not govern (component/memql requires_capability.go);
//   - a holder of `execute app:training/seed`, judged as @requiresCapability
//     judges it: from the caller's role, groups and grants;
//   - the engine's own training run: a run of the trainSpecialist template
//     that the refresh cadence or an approved training request opened, called
//     with the inputs it was opened with.
//
// WHY NOT AN ANNOTATION. The engine's training runs execute under their
// owner's stand-in role (auth.ContextWithPersistedOwner with no captured
// grant: writer), so @requiresCapability would refuse every refresh and every
// approved training request. The run is the evidence instead, read from its
// STORED row rather than from anything the context carries: the template, the
// trigger and the input are written when the run is opened. A fork, replay or
// branch is a new run with its own trigger (fork:, replay:, branch:), and a
// re-run keeps the row but may replace the step's arguments
// (common.StepOverride.Inputs), so the call's arguments are compared with the
// stored input. A person who derives a run from a training run therefore needs
// the part, as a direct call does; a re-run that changes only the level, model
// or prompt keeps the inputs and is admitted.
//
// Fails closed: a run row that cannot be read is no evidence, and the refusal
// says which run and why.
func (i *Integration) mayTrain(ctx context.Context, domainId, specialistId, topic, mode string) error {
	if auth.OriginFromContext(ctx).IsInternal() {
		return nil
	}
	if subject, ok := auth.SubjectFromContext(ctx); ok && auth.CapableFor(ctx, subject, auth.VerbExecute, trainingSeedPart) {
		return nil
	}
	role := ""
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		role = string(ac.Role)
	}
	// The same code and sentence the engine's capability refusal writes, so
	// the OS reads this refusal as it reads one from an annotation.
	refusal := fmt.Sprintf("%s: %q requires the %s on %s capability; the caller (role %q) does not hold it",
		memql.CodeCapabilityNotHeld, "trainSpecialist", auth.VerbExecute, trainingSeedPart, role)
	run, inRun := common.RunFromContext(ctx)
	if !inRun {
		return errors.New(refusal)
	}
	stored, err := i.storedRun(ctx, run.RunId)
	if err != nil {
		return fmt.Errorf("%s, and run %s could not be read to tell whether the engine opened it: %w", refusal, run.RunId, err)
	}
	if !engineOpenedTraining(stored, domainId, specialistId, topic, mode) {
		return fmt.Errorf("%s, and run %s is not a training run the refresh cadence or an approved training request opened with these inputs", refusal, run.RunId)
	}
	return nil
}

// storedRun reads the run a step belongs to, as stored, under the run owner's
// actor (workRunForOwner answers only the reader's own runs), past this node's
// result cache.
func (i *Integration) storedRun(ctx context.Context, runId string) (map[string]any, error) {
	call, err := langparser.RenderCall("workRunForOwner", map[string]any{"runId": runId})
	if err != nil {
		return nil, err
	}
	res, err := i.engine.Execute(memql.ContextWithFreshRead(ctx), "query "+call)
	if err != nil {
		return nil, err
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		return nil, fmt.Errorf("workRunForOwner answered %d rows", len(rows))
	}
	return rows[0], nil
}

// engineOpenedTraining reports whether a stored run row is one the engine
// opened to train exactly these inputs: a run of the trainSpecialist template,
// triggered by the refresh cadence or by an approved training request, whose
// input is what the template's one step hands this builtin. Ids compare in
// either spelling, bare or canonical; an absent mode is the template's default.
func engineOpenedTraining(run map[string]any, domainId, specialistId, topic, mode string) bool {
	if strings.TrimSpace(stringArg(run, "automationName")) != trainSpecialistTemplate {
		return false
	}
	switch strings.TrimSpace(stringArg(run, "triggeredBy")) {
	case work.TriggeredByApprovedTraining, trainingOpenedByCadence:
	default:
		return false
	}
	input, _ := run["input"].(map[string]any)
	openedMode := strings.TrimSpace(stringArg(input, "mode"))
	if openedMode == "" {
		openedMode = "initial"
	}
	sameId := func(a, b string) bool {
		return memql.BareShortId(strings.TrimSpace(a)) == memql.BareShortId(strings.TrimSpace(b))
	}
	return sameId(stringArg(input, "domainId"), domainId) &&
		sameId(stringArg(input, "specialistId"), specialistId) &&
		strings.TrimSpace(stringArg(input, "topic")) == topic &&
		openedMode == mode
}

// loadSpecialist resolves the target specialist's agent row. Returns an empty
// map (not nil) on any failure so the prompt's required-field schema sees an
// object rather than null.
func (i *Integration) loadSpecialist(ctx context.Context, specialistId string) map[string]any {
	if specialistId == "" {
		return map[string]any{}
	}
	res, err := i.engine.Execute(ctx, fmt.Sprintf(`query agentById(agentId:%s)`, langparser.QuoteString(specialistId)))
	if err != nil {
		i.Logger.Warn("trainSpecialist: loadSpecialist failed",
			"component", "knowledge.train", "specialistId", specialistId, "error", err)
		return map[string]any{}
	}
	rows := memql.MaterializeRows(res)
	if len(rows) == 0 {
		return map[string]any{}
	}
	return rows[0]
}

// loadExistingCorpus walks authorized pages until the existing 40-published-
// chunk prompt budget is filled or the source ends. A failed continuation never
// passes a partial corpus to the trainer; callers retain the prior best-effort
// empty-corpus behavior. The list page size is not a training input budget.
func (i *Integration) loadExistingCorpus(ctx context.Context, domainId string) []map[string]any {
	out, err := collectExistingCorpus(memql.ContextWithFreshRead(ctx), i.engine.Execute, fmt.Sprintf(`query documentChunksForDomain(domainId:%s)`, langparser.QuoteString(domainId)))
	if err != nil {
		i.Logger.Warn("trainSpecialist: loadExistingCorpus failed", "component", "knowledge.train", "domainId", domainId, "error", err)
		return nil
	}
	return out
}

var corpusBudgetFilled = errors.New("training corpus prompt budget filled")

func collectExistingCorpus(ctx context.Context, execute func(context.Context, string) (*memql.ExecuteResult, error), call string) ([]map[string]any, error) {
	out := make([]map[string]any, 0, maxExistingCorpusChunks)
	err := memql.WalkQueryPages(ctx, execute, call, 10000, func(result *memql.ExecuteResult) error {
		rows := memql.MaterializeRows(result.OutputPayload())
		for _, row := range rows {
			if !seeddata.Allows(rowStringField(row, "id"), row) {
				continue
			}
			// Review reads may show pending/rejected material. A Trainer prompt may
			// only consume published knowledge, including after another replica's
			// review decision.
			if rowStringField(row, "validationStatus") != "validated" {
				continue
			}
			if b, ok := row["superseded"].(bool); ok && b {
				continue
			}
			entry := map[string]any{
				"chunkId":   rowStringField(row, "id"),
				"sourceRef": rowStringField(row, "sourceRef"),
				"text":      truncateText(rowStringField(row, "text"), existingCorpusTextMaxLen),
			}
			if ca := rowStringField(row, "createdAt"); ca != "" {
				entry["createdAt"] = ca
			}
			out = append(out, entry)
			if len(out) >= maxExistingCorpusChunks {
				return corpusBudgetFilled
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, corpusBudgetFilled) {
		return nil, err
	}
	return out, nil
}

// resetStaleAfterRefresh records a finished refresh on the domain's catalog
// row through the seeder's own stamp (stampDomainSeeded): lastSeededAt, and
// staleSignalCount zeroed. Without it the planner's refresh sweep reads the
// domain as due again as soon as the refresh's six-hour claim lapses.
//
// Best-effort, as before: the trainer's chunks are already written, so a
// failed stamp is logged rather than failing the training goal. Until the
// mutation was declared this call always failed here, which is why
// domain_stamp_test.go now resolves the statement against the real DSL.
func (i *Integration) resetStaleAfterRefresh(ctx context.Context, domainId string) {
	if err := i.stampDomainSeeded(ctx, domainId); err != nil {
		i.Logger.Warn("trainSpecialist: resetStaleAfterRefresh failed",
			"component", "knowledge.train", "domainId", domainId, "error", err)
	}
}

func rowStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// stringArg reads a string capability argument, tolerating absence.
func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return s
}
