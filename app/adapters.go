package app

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/znasllc-io/memql/integrations/email"
	"slices"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/core/common"
)

// AudioEngineAdapter wraps MemQLEngine to satisfy audiows.MemQLExecutor.
type AudioEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *AudioEngineAdapter) ExecuteInsert(ctx context.Context, query string) error {
	_, err := a.Engine.Execute(ctx, query)
	return err
}

// CognitionEngineAdapter wraps MemQLEngine to satisfy cognition.MemQLEngine.
// The key difference: memql.MemQLEngine.Execute returns (*ExecuteResult, error)
// but cognition.MemQLEngine expects (any, error), so this adapter converts the result.
type CognitionEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *CognitionEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	result, err := a.Engine.Execute(ctx, query)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	converted := ConvertExecuteResultToMap(result)
	return converted, nil
}

// WriteAuthoredConstruct hands the planner's member-construct writes to the
// engine's one writer of them: createAuthoringConstruct is @serverOnly
// (memql#6022), and the planner does not stamp internal origin.
func (a *CognitionEngineAdapter) WriteAuthoredConstruct(ctx context.Context, c memql.AuthoredConstructInput) error {
	if a == nil || a.Engine == nil {
		return fmt.Errorf("memql engine not configured")
	}
	return a.Engine.WriteAuthoredConstruct(ctx, c)
}

// WriteAuthoringBundle hands the planner's bundle creations to the engine's
// one writer of them: createAuthoringBundle is @serverOnly (memql#6022), and
// the planner does not stamp internal origin.
func (a *CognitionEngineAdapter) WriteAuthoringBundle(ctx context.Context, b memql.AuthoringBundleInput) error {
	if a == nil || a.Engine == nil {
		return fmt.Errorf("memql engine not configured")
	}
	return a.Engine.WriteAuthoringBundle(ctx, b)
}

// RecordBundleValidation hands the planner's Gate 1 verdicts to the engine's
// one recorder of them: recordBundleValidation is @serverOnly (memql#6022), and
// the planner does not stamp internal origin.
func (a *CognitionEngineAdapter) RecordBundleValidation(ctx context.Context, v memql.BundleValidationInput) error {
	if a == nil || a.Engine == nil {
		return fmt.Errorf("memql engine not configured")
	}
	return a.Engine.RecordBundleValidation(ctx, v)
}

func (a *CognitionEngineAdapter) RegisterIntegration(provider memql.IntegrationProvider) error {
	if a == nil || a.Engine == nil {
		return fmt.Errorf("memql engine not configured")
	}
	return a.Engine.RegisterIntegration(provider)
}

func (a *CognitionEngineAdapter) InvokeAI(ctx context.Context, templateId string, data map[string]any) (any, error) {
	if a == nil || a.Engine == nil {
		return nil, fmt.Errorf("memql engine not configured")
	}
	return a.Engine.InvokeAI(ctx, templateId, data)
}

// InvokeAIStructured delegates to the engine's structured-output path.
// Used by the cognition AI router, prediction analyzer, and any other
// "logic" prompt that wants provider-enforced JSON shape.
func (a *CognitionEngineAdapter) InvokeAIStructured(
	ctx context.Context,
	templateId string,
	data map[string]any,
	schemaName string,
	schema json.RawMessage,
	strict bool,
) (string, error) {
	if a == nil || a.Engine == nil {
		return "", fmt.Errorf("memql engine not configured")
	}
	return a.Engine.InvokeAIStructured(ctx, templateId, data, schemaName, schema, strict)
}

// InvokeAIChatWithFilteredTools delegates to the engine's bounded
// tool-calling loop, restricted to the named tool set. Used by the
// planner integration's trainSpecialist dispatcher to drive the
// Trainer Agent's web-search + chunk-write tool loop.
func (a *CognitionEngineAdapter) InvokeAIChatWithFilteredTools(
	ctx context.Context,
	templateId string,
	data map[string]any,
	toolNames []string,
) (string, error) {
	if a == nil || a.Engine == nil {
		return "", fmt.Errorf("memql engine not configured")
	}
	return a.Engine.InvokeAIChatWithFilteredTools(ctx, templateId, data, toolNames)
}

// RunBundleDryRun delegates to the engine's Gate-2 behavioral dry-run entry
// point (memql#958). Used by the planner authoring loop's Gate-2 handoff
// (#960): it runs a Gate-1-clean bundle's automation under the tiered
// side-effect interception layer (reads real + metered, mutations isolated to
// an ephemeral sandbox partition, webhooks recorded-and-blocked) and returns
// the approval artifact. The adapter exists because RunBundleDryRun needs the
// concrete *MemQLEngine, which the planner's narrow Engine interface does not
// expose.
func (a *CognitionEngineAdapter) RunBundleDryRun(ctx context.Context, req memql.DryRunRequest) (memql.BundleDryRunReport, error) {
	if a == nil || a.Engine == nil {
		return memql.BundleDryRunReport{}, fmt.Errorf("memql engine not configured")
	}
	return memql.RunBundleDryRun(ctx, a.Engine, req)
}

// CompileBundle delegates to the engine's Gate-1 sandbox compile+bind harness
// (memql#956). Used by the planner authoring loop's emit/repair pass (#960) and
// the everyday-task capture orchestrator (#1161): it compiles + binds a
// candidate bundle's constructs in isolation (never the live engine Init path)
// and returns per-construct diagnostics. The adapter exists because
// SandboxCompileBundleWithEngine needs the concrete *MemQLEngine, which the
// planner's narrow Engine interface does not expose.
func (a *CognitionEngineAdapter) CompileBundle(constructs []memql.SandboxConstruct) memql.SandboxReport {
	if a == nil || a.Engine == nil {
		return memql.SandboxReport{OK: false}
	}
	return memql.SandboxCompileBundleWithEngine(constructs, a.Engine)
}

// CatalogNearMatches delegates to the engine's compose-first fuzzy retrieval
// (memql#957): embed a need's match text and rank the caller's cataloged
// constructs by cosine similarity. Used by the authoring design pass to decide
// reuse-vs-author. The adapter exists because CatalogNearMatches is a method on
// the concrete *MemQLEngine, which the planner's narrow Engine interface does
// not expose.
func (a *CognitionEngineAdapter) CatalogNearMatches(ctx context.Context, matchText string, limit int) ([]memql.CatalogNearMatch, error) {
	if a == nil || a.Engine == nil {
		return nil, fmt.Errorf("memql engine not configured")
	}
	return a.Engine.CatalogNearMatches(ctx, matchText, limit)
}

// ToolCallee delegates to the engine's answer of how a tool's call is written
// as a statement (memql#5370). The planner's transcript capture writes each
// recorded tool call as the construct call its handler makes; the adapter
// exists because the tool registry is on the concrete *MemQLEngine.
func (a *CognitionEngineAdapter) ToolCallee(tool string) (kind, callee string, ok bool) {
	if a == nil || a.Engine == nil {
		return "", "", false
	}
	return a.Engine.ToolCallee(memql.HarnessToolBinding(tool))
}

func (a *CognitionEngineAdapter) RenderPrompt(templateId string, data map[string]any) (string, error) {
	if a == nil || a.Engine == nil {
		return "", fmt.Errorf("memql engine not configured")
	}
	return a.Engine.RenderPrompt(templateId, data)
}

// THE THREE PROVIDER-LOOKUP PASSTHROUGHS ARE GONE (epic memql#5127, design
// D2). ChatStreamProvider, ChatStreamProviderByName and
// ChatStreamWithToolsProviderByName each forwarded a registry lookup out to an
// integration, and each had exactly zero callers -- not through this adapter,
// not through memql.IntegrationEngineAccess, and not through
// agent.MemQLEngine, which declared the third one and never invoked it. They
// were deleted rather than re-pointed onto the resolver, because re-pointing a
// method nobody calls builds a second seam to maintain and proves nothing.
//
// The interface declarations went with them, so the shape is gone rather than
// merely unimplemented; an integration that needs a streaming provider now
// declares a level and a modality like every other call site.

func (a *CognitionEngineAdapter) ToolDefinitionsForNames(names []string) []common.ToolDefinition {
	if a == nil || a.Engine == nil {
		return nil
	}
	bound := make([]string, len(names))
	for n, name := range names {
		bound[n] = memql.HarnessToolBinding(name)
	}
	return a.Engine.ToolDefinitionsForNames(bound)
}

// ToolAgentRoles answers the agent roles that may call a tool -- its
// @requiresAgentRole -- and none when any agent may or the engine has no such
// tool. Owned work offers a tool only on a turn whose acting agent it admits
// (integrations/agent work_execution.go); the adapter exists because the tool
// registry is on the concrete *MemQLEngine.
func (a *CognitionEngineAdapter) ToolAgentRoles(tool string) []string {
	if a == nil || a.Engine == nil || a.Engine.Tools() == nil {
		return nil
	}
	t, err := a.Engine.Tools().Get(memql.HarnessToolBinding(tool))
	if err != nil || t == nil {
		return nil
	}
	return slices.Clone(t.RequiresAgentRole)
}

func (a *CognitionEngineAdapter) ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error) {
	if a == nil || a.Engine == nil {
		return "", fmt.Errorf("memql engine not configured")
	}
	raw, err := a.Engine.ExecuteToolByName(ctx, memql.HarnessToolBinding(name), args)
	if err != nil {
		return "", err
	}
	return agentToolResultText(raw)
}

func (a *CognitionEngineAdapter) ResolveSkills(ctx context.Context, skillIds []string) (memql.SkillBundle, error) {
	if a == nil || a.Engine == nil {
		return memql.SkillBundle{}, fmt.Errorf("memql engine not configured")
	}
	return a.Engine.ResolveSkills(ctx, skillIds)
}

// CognitionProviderAdapter IS DELETED (epic memql#5127, design D2). It handed
// a caller the registry entry's raw client by name, which is the reach this
// epic fences off -- and it did so for an interface that no longer exists:
// `cognition.AIProviderRegistry` survived in this file's own doc comment and
// nowhere else in the tree, the type was never constructed, and neither
// GetProvider nor DefaultProvider had a caller. It answered `(any, bool)`,
// so every user of it would have had to type-assert its way back to a
// modality the router now decides.
//
// It was also one of the last readers of the registry DEFAULT, which epic
// memql#5137 removes: `DefaultProvider()` asked the registry which provider was
// "the" one, and since every concrete record is a paid vendor model that answer
// was whichever entry a map yielded first.

// AttachmentEngineAdapter wraps MemQLEngine to satisfy server.MemQLExecutor.
type AttachmentEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *AttachmentEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	return a.Engine.Execute(ctx, query)
}

// RecordedAccountOfRow and PersonMayReadRow are the engine's client boundary
// as the download route's Library store asks it (server.LibraryShareBoundary):
// a shared file is served only to a person the boundary would let read it, and
// a store whose engine cannot be asked serves none (EngineLibraryStore.SharedFile).
func (a *AttachmentEngineAdapter) RecordedAccountOfRow(ctx context.Context, concept, id string) (string, bool, error) {
	return a.Engine.RecordedAccountOfRow(ctx, concept, id)
}

func (a *AttachmentEngineAdapter) PersonMayReadRow(ctx context.Context, userID, concept, id string, payload map[string]any) (bool, error) {
	return a.Engine.PersonMayReadRow(ctx, userID, concept, id, payload)
}

// The adapter must answer the boundary, or every shared file is refused.
var _ server.LibraryShareBoundary = (*AttachmentEngineAdapter)(nil)

// ShopperEngineAdapter wraps MemQLEngine to satisfy server.MemQLExecutor for
// a pack's declared SHOPPER SURFACE (epic memql#5532, issue memql#5551).
//
// ITS OWN ADAPTER RATHER THAN A SHARED ONE, matching every other consumer
// in this file, because the seam is where a future difference would land:
// this is the only executor in the tree reached by an unauthenticated member
// of the public, and a shared adapter would make narrowing it later a change
// to everybody's path.
type ShopperEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *ShopperEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	return a.Engine.Execute(ctx, query)
}

// ConvertExecuteResultToMap converts *memql.ExecuteResult to map[string]any
// so that the cognition integration can access it uniformly.
func ConvertExecuteResultToMap(result *memql.ExecuteResult) map[string]any {
	if result == nil {
		return nil
	}

	response := make(map[string]any)

	// Include shaped output data if available (from shape() queries)
	output := result.OutputPayload()
	if output != nil && output != result.Bundle {
		response["data"] = output
	}

	bundle := result.Bundle
	if bundle == nil {
		return response
	}

	bundleMap := make(map[string]any)

	// Convert nodes - MUST be []any for type assertion in extraction code
	nodes := make([]any, 0, len(bundle.Nodes))
	for _, node := range bundle.Nodes {
		if node == nil {
			continue
		}
		nodeMap := map[string]any{
			"id":      node.Id,
			"concept": node.Concept,
			"type":    node.Type,
		}

		if node.Payload != nil {
			nodeMap["payload"] = node.Payload.AsMap()
		}

		nodes = append(nodes, nodeMap)
	}
	bundleMap["nodes"] = nodes
	bundleMap["rootIds"] = bundle.RootIds

	response["bundle"] = bundleMap

	return response
}

// OutboundEngineAdapter wraps MemQLEngine to satisfy outbound.Engine
// (memql#2521). Same shape as CognitionEngineAdapter's Execute seam:
// the worker wants (any, error) so its tests can fake flat row
// envelopes; MaterializeRows unwraps either form.
type OutboundEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *OutboundEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	result, err := a.Engine.Execute(ctx, query)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// InboundEngineAdapter wraps MemQLEngine to satisfy inbound.Engine
// (memql#2957). Mirrors OutboundEngineAdapter: the receiver wants the
// (any, error) seam so its tests drive the staging call without a database.
type InboundEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *InboundEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	result, err := a.Engine.Execute(ctx, query)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CampaignsEngineAdapter wraps MemQLEngine to satisfy campaigns.Engine
// (memql#3348). Same (any, error) seam as the outbound and inbound
// adapters, for the same reason: the sending engine's tests fake flat
// row envelopes so suppression, resume and rate-limit behaviour are
// provable without a database, and MaterializeRows unwraps either form.
type CampaignsEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *CampaignsEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	result, err := a.Engine.Execute(ctx, query)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (a *CampaignsEngineAdapter) OrganizationCapable(ctx context.Context, account, verb, resource string) bool {
	return a.Engine.OrganizationCapable(ctx, account, verb, resource)
}

// InvokeAIChatWithFilteredTools is the engine's bounded tool loop, for the one
// campaigns step that calls a model: an email composition run
// (component/campaigns/compose_run.go), whose call on the Apps route is one
// app session that takes the step whole.
func (a *CampaignsEngineAdapter) InvokeAIChatWithFilteredTools(ctx context.Context, templateID string, data map[string]any, toolNames []string) (string, error) {
	return a.Engine.InvokeAIChatWithFilteredTools(ctx, templateID, data, toolNames)
}

// campaignEmailSender resolves the email sender off the integration
// registry at SEND time (memql#3348), mirroring outbound.EmailTransport:
// on a booting node the plug-in registry may not be populated yet, so a
// sender captured at wiring time would be nil forever.
//
// A NAMED method rather than the closure it started as, deliberately.
// An anonymous function inside engineAndBus would renumber every later
// `engineAndBus$N` in the architecture model, and
// TestArchitectureModelIsNotStale reads a removed `$1` edge as the model
// asserting a call the code no longer contains -- forcing a full
// `make arch-model` regeneration that sweeps unrelated concurrent work
// into this diff. Naming it keeps the change additive, which the gate
// allows.
func (a *App) campaignEmailSender() email.Sender {
	prov := a.engine.Integrations().Provider("email")
	if prov == nil {
		return nil
	}
	emailInt, ok := prov.(*email.Integration)
	if !ok || emailInt == nil {
		return nil
	}
	return emailInt.SenderAccess()
}

func (a *App) emailIntegration() *email.Integration {
	provider := a.engine.Integrations().Provider("email")
	integration, _ := provider.(*email.Integration)
	return integration
}

// EdgeEngineAdapter wraps MemQLEngine to satisfy edge.Engine (memql#3710).
// Same (any, error) seam as the outbound, inbound and campaigns adapters --
// edge.NewEngineExecutor's own tests fake this narrow shape directly, and
// MaterializeRows unwraps either form.
type EdgeEngineAdapter struct {
	Engine *memql.MemQLEngine
}

func (a *EdgeEngineAdapter) SandboxSessionActive(ctx context.Context, siteID, userID, sessionID string, epoch int64) bool {
	standing := verifier.SessionStanding{Source: &identity.Store{Engine: a.Engine, Logger: a.Engine.Logger}}
	credential := verifier.SessionCredential{UserId: "v1:identity:user:" + memql.BareShortId(userID), SessionId: sessionID, RevocationEpoch: epoch}
	return standing.Check(ctx, credential) == nil && a.Engine.SiteSandboxMember(ctx, siteID, userID)
}

func (a *EdgeEngineAdapter) Execute(ctx context.Context, query string) (any, error) {
	result, err := a.Engine.Execute(ctx, query)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Shared context management for agent turns regardless of their UI surface.
func (a *CognitionEngineAdapter) CompactWorkContext(ctx context.Context, messages []common.ChatMessage, tools []common.ToolDefinition, target int) ([]common.ChatMessage, error) {
	return a.Engine.CompactWorkContext(ctx, messages, tools, target)
}

func (a *CognitionEngineAdapter) PauseWorkForBudget(ctx context.Context, ceiling *memql.RunCeilingError, messages []common.ChatMessage) error {
	return a.Engine.PauseWorkForBudget(ctx, ceiling, messages)
}

func (a *CognitionEngineAdapter) PrepareWorkTool(ctx context.Context) error {
	return a.Engine.PrepareWorkTool(ctx)
}
func (a *CognitionEngineAdapter) WorkCallFailure(ctx context.Context) error {
	return a.Engine.WorkCallFailure(ctx)
}
func (a *CognitionEngineAdapter) ContextWithWorkCallDeadline(ctx context.Context) (context.Context, context.CancelFunc, error) {
	return a.Engine.ContextWithWorkCallDeadline(ctx)
}
func (a *CognitionEngineAdapter) SaveWorkContinuation(ctx context.Context, messages []common.ChatMessage) error {
	return a.Engine.SaveWorkContinuation(ctx, messages)
}
func (a *CognitionEngineAdapter) DelegatedWorkHumanWait(ctx context.Context, sessionID string) error {
	return a.Engine.DelegatedWorkHumanWait(ctx, sessionID)
}
func (a *CognitionEngineAdapter) RestoreWorkContinuation(ctx context.Context, messages []common.ChatMessage) ([]common.ChatMessage, error) {
	return a.Engine.RestoreWorkContinuation(ctx, messages)
}
func (a *CognitionEngineAdapter) ReadWorkReplanSources(ctx context.Context) (string, error) {
	return a.Engine.ReadWorkReplanSources(ctx)
}

func (a *CognitionEngineAdapter) ReadWorkReplyReview(ctx context.Context) (memql.WorkReplyReviewCheckpoint, error) {
	return a.Engine.ReadWorkReplyReview(ctx)
}
func (a *CognitionEngineAdapter) SaveWorkReplyReview(ctx context.Context, binding memql.WorkReplyReviewBinding, value json.RawMessage) error {
	return a.Engine.SaveWorkReplyReview(ctx, binding, value)
}

func (a *CognitionEngineAdapter) ReadLegacyWorkOutcome(ctx context.Context) (*memql.WorkDelegatedOutcome, error) {
	return a.Engine.ReadLegacyWorkOutcome(ctx)
}
func (a *CognitionEngineAdapter) WorkDelegatedOutcomeSource(ctx context.Context, id string, messages []common.ChatMessage) ([]common.ChatMessage, error) {
	return a.Engine.WorkDelegatedOutcomeSource(ctx, id, messages)
}
func (a *CognitionEngineAdapter) FormatWorkOutcome(ctx context.Context, input memql.WorkDelegatedOutcome, schema json.RawMessage) (string, error) {
	return a.Engine.FormatWorkOutcome(ctx, input, schema)
}
func (a *CognitionEngineAdapter) ReadCompletedWorkOutcomeFormat(ctx context.Context, input memql.WorkDelegatedOutcome) (string, error) {
	return a.Engine.ReadCompletedWorkOutcomeFormat(ctx, input)
}

// InvokeAIStructured keeps model routing and strict output validation at the engine seam.
func (a *CampaignsEngineAdapter) InvokeAIStructured(ctx context.Context, templateID string, data map[string]any, schemaName string, schema json.RawMessage, strict bool) (string, error) {
	return a.Engine.InvokeAIStructured(ctx, templateID, data, schemaName, schema, strict)
}

func (a *CognitionEngineAdapter) ReadWorkGuidance(ctx context.Context) ([]memql.WorkGuidance, error) {
	return a.Engine.ReadWorkGuidance(ctx)
}
func (a *CognitionEngineAdapter) ReadWorkGuidancePage(ctx context.Context, after memql.WorkGuidanceCursor) (memql.WorkGuidancePage, error) {
	return a.Engine.ReadWorkGuidancePage(ctx, after)
}
func (a *CognitionEngineAdapter) AcknowledgeWorkGuidancePage(ctx context.Context, through memql.WorkGuidanceCursor) error {
	return a.Engine.AcknowledgeWorkGuidancePage(ctx, through)
}
func (a *CognitionEngineAdapter) AcknowledgeWorkGuidance(ctx context.Context, ids []string) error {
	return a.Engine.AcknowledgeWorkGuidance(ctx, ids)
}

func (a *CognitionEngineAdapter) RecoverWorkModelCall(ctx context.Context, failure string, attempt, maxRetries int, messages []common.ChatMessage) (bool, error) {
	return a.Engine.RecoverWorkModelCall(ctx, failure, attempt, maxRetries, messages)
}
