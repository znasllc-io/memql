//go:build agent || utcp

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"path"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	workerservice "github.com/znasllc-io/memql/component/worker"
	"github.com/znasllc-io/memql/core/common"
	permission "github.com/znasllc-io/memql/core/computerpermission"
	"github.com/znasllc-io/memql/core/id"
)

// genOutputIdEngine is the content-id engine used to derive deterministic
// generatedOutput ids. Safe for concurrent use.
var genOutputIdEngine = id.NewUntracked()

// deriveGeneratedOutputId mints a deterministic v1:library:generatedOutput
// id from the producing (source, ownerUserId, stableKey). Deterministic by
// design: inserting with the same outputId re-versions the same logical
// row (the indexGeneratedOutputOnCreate automation is idempotent), so a
// re-run of the same producing action updates in place instead of minting
// a duplicate. NEVER derive from time -- that would defeat the idempotency
// the Library index relies on. Built on core/id (content-addressed SHA256)
// per the integrations no-raw-sha256 conformance rule.
func deriveGeneratedOutputId(source, ownerUserId, stableKey string) string {
	h := genOutputIdEngine.MustFromMap(map[string]any{
		"source":      source,
		"ownerUserId": ownerUserId,
		"stableKey":   stableKey,
	})
	return "genout-" + string(h)[:16]
}

// pathBasename returns the final path element, suitable for a Library
// title. Uses forward-slash semantics (path, not filepath) so remote
// POSIX paths resolve consistently regardless of the agent host OS.
func pathBasename(p string) string {
	p = strings.TrimRight(strings.TrimSpace(p), "/")
	if p == "" {
		return ""
	}
	return path.Base(p)
}

// formatForWorkerPath maps a computer-use file path to the
// v1:library:generatedOutput.format vocabulary by its extension, so a
// computer-use deliverable lands in the Library with the right viewer
// classification instead of always inheriting the markdown default
// (memql#789). Mirrors the workbench integration's formatForExtension.
// Note: generatedOutput.format has no "conversation" member, so the
// returned value is restricted to that concept's enum.
func formatForWorkerPath(p string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(pathBasename(p)), "."))
	switch ext {
	case "md", "markdown":
		return "markdown"
	case "pdf":
		return "pdf"
	case "doc", "docx", "odt", "rtf":
		return "document"
	case "csv", "tsv", "xls", "xlsx", "ods":
		return "spreadsheet"
	case "png", "jpg", "jpeg", "gif", "webp", "svg", "bmp", "tiff":
		return "image"
	case "txt", "log", "json", "yaml", "yml", "xml", "html", "htm",
		"go", "py", "js", "ts", "sh", "toml", "ini", "conf", "":
		return "text"
	default:
		return "other"
	}
}

// Integration registers the agent-side worker capabilities with the
// MemQL engine. Four capabilities are exposed:
//
//   - dispatchHost     -- workerHost.<action> dispatch entry
//   - dispatchComputer -- workerComputer.<action> dispatch entry
//   - listWorkers      -- list the caller's connected workers
//   - status           -- live three-state availability check
//     (connected / disconnected / unconfigured),
//     matches the agentReply prompt's seed
//
// The first two route through the same Dispatcher; the
// discriminator lives in the args. Calls land here from the agent
// tool loop via @executor("integration.agentworker.X") on the
// builtin functions.
type Integration struct {
	ScopeRequester func(context.Context, string, string, map[string]any) (string, error)
	dispatcher     *Dispatcher
	registry       *workerservice.Registry
	engine         *memql.MemQLEngine
	logger         *slog.Logger
	// uploader + bucket are the blob-storage attachment surface (memql#794;
	// bucket is the Azure Blob container name). When present (injected on
	// the agent node where a container is configured),
	// a successful computer-use fs_write uploads the bytes the agent forwarded
	// to the worker so the Library generatedOutput row carries a real
	// attachmentId and the file is downloadable. Without them (or when the
	// written content isn't recoverable agent-side), the row stays a
	// worker-local pointer naming the origin machine (memql#789).
	uploader attachmentUploader
	bucket   string
}

// attachmentUploader is the narrow blob storage upload surface (same shape as the
// workbench integration's). Implemented by the azureblob uploader; injected via
// SetAttachmentUploader from app/transport_agent.go.
type attachmentUploader interface {
	Upload(ctx context.Context, bucket, objectName string, data []byte, contentType string) (string, error)
}

// SetAttachmentUploader injects the blob storage uploader + bucket. Called once from
// app/transport_agent.go after the uploader is constructed, and only when a
// bucket is configured (mirrors the workbench wiring, memql#733/#742). nil-safe:
// without it, computer-use outputs stay worker-local pointer rows.
func (i *Integration) SetAttachmentUploader(u attachmentUploader, bucket string) {
	i.uploader = u
	i.bucket = bucket
}

// planPartitionId resolves a Plan's partitionId from its id (memql#794). The worker
// Request carries no space, but the attachment needs one for the blob object
// path + the /api/spaces/{partitionId}/attachments download route. Mirrors the
// store's PlanScope lookup. Empty on any miss.
func (i *Integration) planPartitionId(ctx context.Context, runId string) string {
	if i.engine == nil || strings.TrimSpace(runId) == "" {
		return ""
	}
	res, err := i.engine.Execute(ctx, fmt.Sprintf(`query planById(runId:%s)`, langparser.QuoteString(runId)))
	if err != nil || res == nil || res.Bundle == nil || len(res.Bundle.Nodes) == 0 {
		return ""
	}
	return strings.TrimSpace(stringField(res.Bundle.Nodes[0], "partitionId"))
}

// workerMimeType maps a filename to a MIME type for a computer-use upload.
// Extension-driven via the stdlib table, with a text/plain fallback (the
// common produceArtifact case is markdown/text).
func workerMimeType(fileName string) string {
	if ext := path.Ext(fileName); ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
		if strings.EqualFold(ext, ".md") || strings.EqualFold(ext, ".markdown") {
			return "text/markdown"
		}
	}
	return "text/plain; charset=utf-8"
}

// uploadWorkerAttachment uploads the bytes the agent forwarded for a
// computer-use fs_write to blob storage and mints a v1:common:attachment row, returning
// its id (memql#794). The bytes are the SAME `content` the agent sent the
// worker, so no worker->agent round-trip and no binary-unsafe fs_read is
// needed (the memql#742 insight, applied to the computer-use path). Returns ""
// on any failure so the caller falls back to a worker-local pointer row.
func (i *Integration) uploadWorkerAttachment(ctx context.Context, runId, filePath, fileName, partitionId, ownerUserId string, data []byte) string {
	if i.uploader == nil || i.bucket == "" || partitionId == "" || len(data) == 0 {
		return ""
	}
	mimeType := workerMimeType(fileName)
	det := string(genOutputIdEngine.MustFromMap(map[string]any{"runId": runId, "path": filePath}))[:16]
	objectName := fmt.Sprintf("spaces/%s/attachments/%s/%s", partitionId, det, fileName)

	blobUrl, err := i.uploader.Upload(ctx, i.bucket, objectName, data, mimeType)
	if err != nil {
		if i.logger != nil {
			i.logger.Warn("worker integration: attachment blob upload failed -- using pointer row",
				"run_id", runId, "path", filePath, "error", err)
		}
		return ""
	}

	attachmentId := partitionId + ":" + det
	call := fmt.Sprintf(
		`mutation mutationCreateAttachment(attachmentId:%s, partitionId:%s, fileName:%s, mimeType:%s, fileSize:%d, blobUrl:%s, status:%s, uploadedBy:%s)`,
		langparser.QuoteString(attachmentId), langparser.QuoteString(partitionId), langparser.QuoteString(fileName), langparser.QuoteString(mimeType), len(data), langparser.QuoteString(blobUrl), langparser.QuoteString("ready"), langparser.QuoteString(ownerUserId))
	if _, err := i.engine.Execute(ctx, call); err != nil {
		if i.logger != nil {
			i.logger.Warn("worker integration: attachment row create failed -- using pointer row",
				"run_id", runId, "attachment_id", attachmentId, "error", err)
		}
		return ""
	}
	return attachmentId
}

// NewIntegration constructs the integration over an existing
// Dispatcher. Engine is used by the `status` capability to query
// v1:worker:registration rows when no online worker is in the
// registry (the configured-but-offline check). Pass nil if the
// engine isn't available -- status will return "" in that case.
// Logger is used for diagnostic logging in the status handler so
// "Sofia says unconfigured but the pill is green" reports have
// trace data on the agent side; pass nil to suppress.
// Dispatcher exposes the integration's dispatcher so the cluster phase can
// inject the cross-node forward (memql#4352). The forward needs the
// PeerManager, which does not exist when the integration is constructed.
func (i *Integration) Dispatcher() *Dispatcher {
	if i == nil {
		return nil
	}
	return i.dispatcher
}

func NewIntegration(dispatcher *Dispatcher, registry *workerservice.Registry, engine *memql.MemQLEngine, logger *slog.Logger) *Integration {
	return &Integration{dispatcher: dispatcher, registry: registry, engine: engine, logger: logger}
}

// IntegrationName implements memql.IntegrationProvider.
func (i *Integration) IntegrationName() string { return "agentworker" }

// Capabilities implements memql.IntegrationProvider.
func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{
			Name:        "dispatchHost",
			Description: "Dispatch a workerHost.<action> call to the caller's worker. Args: action (string), <action> (object).",
			Handler:     i.handleDispatchHost,
			ArgsSchema: map[string]string{
				"action":        "string (required) -- one of exec / fs_read / fs_write / fs_list / fs_stat / http_fetch",
				"args":          "object (required) -- per-action args",
				"agentId":       "string (required) -- calling agent id",
				"ownerUserId":   "string (required) -- session-owner user id",
				"runId":         "string (optional) -- if invoked from a plan task",
				"stepId":        "string (optional) -- if invoked from a plan task",
				"correlationId": "string (optional) -- audit linkage",
			},
		},
		{
			Name:        "dispatchComputer",
			Description: "Dispatch a workerComputer.<action> call to the caller's computer-use-capable worker.",
			Handler:     i.handleDispatchComputer,
			ArgsSchema: map[string]string{
				"action":        "string (required) -- one of capabilities / wait / screenshot / cursor_position / mouse_move / mouse_click / mouse_down / mouse_up / mouse_drag / mouse_scroll / key_type / key_combo / key_hold / display_info / window_list / window_focus",
				"args":          "object (required)",
				"agentId":       "string (required)",
				"ownerUserId":   "string (required)",
				"runId":         "string (optional)",
				"stepId":        "string (optional)",
				"correlationId": "string (optional)",
			},
		},
		{
			Name:        "listWorkers",
			Description: "List workers connected for the caller. Args: ownerUserId (string).",
			Handler:     i.handleListWorkers,
			ArgsSchema: map[string]string{
				"ownerUserId": "string (required)",
			},
		},
		{
			Name:        "status",
			Description: "Resolve live computer-use availability (connected / disconnected / unconfigured) for the caller's owner. Mirrors the agentReply prompt's seed but pulled fresh at call time.",
			Handler:     i.handleStatus,
			ArgsSchema: map[string]string{
				"ownerUserId": "string (required) -- session-owner user id",
				"agentId":     "string (optional) -- calling agent id (audit only)",
			},
		},
		{
			Name:        "requestScope",
			Description: "Ask for a durable, run-scoped computer-access approval in Nexus before using a personal machine.",
			Handler:     i.handleRequestScope,
			ArgsSchema: map[string]string{
				"operation":      "object -- required for directory reads and exact commands; checked against saved permissions",
				"sessionKind":    "string -- desktop / file_write / http only; explicit expiring access instead of operation",
				"intent":         "string (required) -- short imperative summary",
				"requestedScope": "string (required) -- observe / full (legacy `interact` accepted for backward compat, treated as full)",
				"summary":        "string (required) -- one-paragraph card body",
				"agentId":        "string (required)",
				"ownerUserId":    "string (required)",
				"partitionId":    "string (optional) -- target space for the canvas card",
			},
		},
	}
}

func (i *Integration) handleDispatchHost(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return i.handleDispatch(ctx, "workerHost", args)
}

func (i *Integration) handleDispatchComputer(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return i.handleDispatch(ctx, "workerComputer", args)
}

func (i *Integration) handleDispatch(ctx context.Context, tool string, args map[string]any) ([]memorynodes.MemoryNode, error) {
	if i.dispatcher == nil {
		return nil, fmt.Errorf("worker integration: dispatcher not configured")
	}
	action := strings.TrimSpace(asString(args["action"]))
	if action == "" {
		return nil, fmt.Errorf("worker integration: action required")
	}
	// The command runs on the OWNER's machine, so the owner is the caller
	// unless the context may act for another user (memql.CallOwner) --
	// decided before anything is routed or dispatched.
	owner, err := memql.CallOwner(ctx, tool, asString(args["ownerUserId"]))
	if err != nil {
		return nil, err
	}
	innerArgs, _ := args["args"].(map[string]any)
	req := Request{
		Tool:          tool,
		Action:        action,
		Args:          innerArgs,
		AgentId:       strings.TrimSpace(asString(args["agentId"])),
		OwnerUserId:   owner,
		RunId:         strings.TrimSpace(asString(args["runId"])),
		StepId:        strings.TrimSpace(asString(args["stepId"])),
		CorrelationId: strings.TrimSpace(asString(args["correlationId"])),
		// Needs, never a machine (design D4). There is no workerId argument to
		// read here because there is no workerId argument on the builtin.
		RequireLabels: LabelsFromArgs(args["requireLabels"]),
		PreferLabels:  LabelsFromArgs(args["preferLabels"]),
		ReroutedFrom:  strings.TrimSpace(asString(args["reroutedFrom"])),
		Timeout:       dispatchTimeoutFor(innerArgs),
	}
	if req.OwnerUserId == "" || req.AgentId == "" {
		return nil, fmt.Errorf("worker integration: agentId and ownerUserId required")
	}
	res, err := i.dispatcher.Dispatch(ctx, req)
	if err != nil {
		return nil, err
	}

	// Library promotion (memql#722): a successful fs_write through a
	// worker is a standalone deliverable the user should be able to
	// find in their Library. Best-effort -- a promotion failure must
	// never break the producing tool call, so errors are logged and
	// swallowed. Only fs_write produces a durable artifact; exec /
	// fs_read / fs_list / fs_stat / http_fetch are read-only or have
	// no addressable deliverable, so they are skipped.
	if res.OK && action == "fs_write" {
		i.promoteWorkerOutput(ctx, req)
	}

	payload, _ := json.Marshal(map[string]any{
		"ok":            res.OK,
		"output":        rawOrString(res.OutputJSON),
		"errorCode":     res.ErrorCode,
		"errorMessage":  res.ErrorMessage,
		"bytesIn":       res.BytesIn,
		"bytesOut":      res.BytesOut,
		"outputPreview": res.OutputPreview,
	})
	nodes := []memorynodes.MemoryNode{{
		ID:        fmt.Sprintf("worker-call:%d", time.Now().UnixNano()),
		Concept:   "integration:worker:result",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}}
	if !res.OK {
		// Native compositions may inspect the failed receipt. The builtin error
		// still prevents an automation from journaling it as a completed effect.
		return nodes, memql.WorkerToolExecutionFailure(tool, action, nodes)
	}
	return nodes, nil
}

// dispatchAnswerMargin is how much longer than a command's own time limit
// the dispatch waits for its answer: the worker ends the command at its limit,
// and the answer still has to cross the stream.
const dispatchAnswerMargin = 30 * time.Second

// dispatchTimeoutCeiling bounds a dispatch however long a command asked to
// run: a caller cannot hold a dispatch -- and the stream slot under it --
// open indefinitely by naming a large timeoutSec.
const dispatchTimeoutCeiling = time.Hour

// dispatchTimeoutFor is how long the dispatch of one action waits for its
// answer. A COMMAND'S OWN TIME LIMIT CAN ONLY LENGTHEN IT (epic memql#5408):
// the worker ends an exec at its timeoutSec, so a dispatch that waited only
// the default five minutes abandoned a command given ten with the machine
// still running it -- a replayed step the recording let run longer could
// never match. Zero leaves the dispatcher's default, and a limit shorter than
// the default never shortens it, so no caller's dispatch got less time than
// it had before.
func dispatchTimeoutFor(actionArgs map[string]any) time.Duration {
	var secs float64
	switch v := actionArgs["timeoutSec"].(type) {
	case float64:
		secs = v
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0
		}
		secs = f
	default:
		return 0
	}
	if math.IsNaN(secs) || secs <= 0 {
		return 0
	}
	if secs >= dispatchTimeoutCeiling.Seconds() {
		return dispatchTimeoutCeiling
	}
	wait := time.Duration(secs*float64(time.Second)) + dispatchAnswerMargin
	if wait <= workerservice.DispatchTimeoutDefault {
		return 0
	}
	if wait > dispatchTimeoutCeiling {
		return dispatchTimeoutCeiling
	}
	return wait
}

// promoteWorkerOutput records a v1:library:generatedOutput row for a
// file a worker just wrote to the remote host. The worker writes on a
// REMOTE machine, so there are no in-process bytes to attach -- the row
// is a pointer with a human note carrying the written path. Idempotent:
// the outputId is derived deterministically from (ownerUserId, runId,
// path) so a re-run of the same write re-versions the same logical row
// rather than minting duplicates. Best-effort: any error is logged and
// swallowed so a Library failure can't break the worker tool call.
func (i *Integration) promoteWorkerOutput(ctx context.Context, req Request) {
	if i.engine == nil {
		return
	}
	path := strings.TrimSpace(asString(req.Args["path"]))
	if path == "" {
		// No addressable artifact -- nothing meaningful to surface.
		return
	}
	ownerUserId := strings.TrimSpace(req.OwnerUserId)
	if strings.TrimSpace(ownerUserId) == "" {
		return
	}

	outputId := deriveGeneratedOutputId("computer_use", ownerUserId, req.RunId+":"+path)
	title := pathBasename(path)
	if title == "" {
		title = path
	}

	// Resolve WHICH of the user's registered machines produced this file
	// (memql#789). The dispatcher routes to a connected worker for the
	// owner; surface that machine's id + name as provenance so the Library
	// can say "Computer use - <machine>" and detect the current machine.
	// For a single connected worker (the common case) this is exact; with
	// several connected we take the first, matching the dispatcher's own
	// owner-scoped resolution.
	var workerId, workerName string
	if i.registry != nil {
		if workers := i.registry.WorkersForUser(ownerUserId); len(workers) > 0 {
			workerId = strings.TrimSpace(workers[0].RegistrationId)
			workerName = strings.TrimSpace(workers[0].Name)
		}
	}

	machineLabel := workerName
	if machineLabel == "" {
		machineLabel = "the connected computer"
	}
	format := formatForWorkerPath(path)

	mutationCtx := withUserActor(ctx, ownerUserId)

	// Make the file DOWNLOADABLE when we can (memql#794): the agent already
	// holds the `content` it forwarded to the worker for this fs_write, so
	// upload those bytes to blob storage as a v1:common:attachment and carry the
	// attachmentId on the generatedOutput. No worker->agent round-trip, no
	// binary-unsafe fs_read. Falls back to a worker-local pointer row when the
	// content isn't recoverable agent-side (e.g. a binary write) or no blob
	// uploader is configured -- in that case the Library still names the origin
	// machine (memql#789) and the frontend shows "lives on <machine>".
	content := asString(req.Args["content"])
	partitionId := i.planPartitionId(mutationCtx, req.RunId)
	var attachmentId string
	if content != "" {
		attachmentId = i.uploadWorkerAttachment(mutationCtx, req.RunId, path, title, partitionId, ownerUserId, []byte(content))
	}

	var body string
	if attachmentId != "" {
		body = fmt.Sprintf("File written on %s at `%s` and saved to your Library.", machineLabel, path)
	} else {
		body = fmt.Sprintf("File written to %s at `%s`.", machineLabel, path)
	}

	// ownerUserId is NOT passed: createGeneratedOutput stamps it from
	// actor.userId (memql#2989), and mutationCtx carries exactly that
	// actor. The blank-owner early return above is load-bearing --
	// withUserActor returns ctx UNCHANGED for a blank owner, which would
	// attribute the row to the inbound caller instead.
	var b strings.Builder
	fmt.Fprintf(&b, `mutation createGeneratedOutput(outputId:%s, title:%s, body:%s, source:%s, format:%s`,
		langparser.QuoteString(outputId), langparser.QuoteString(title), langparser.QuoteString(body), langparser.QuoteString("computer_use"), langparser.QuoteString(format))
	if req.AgentId != "" {
		fmt.Fprintf(&b, `, producedByAgentId:%s`, langparser.QuoteString(req.AgentId))
	}
	if req.RunId != "" {
		fmt.Fprintf(&b, `, producedByPlanId:%s`, langparser.QuoteString(req.RunId))
	}
	if workerId != "" {
		fmt.Fprintf(&b, `, producedByWorkerId:%s`, langparser.QuoteString(workerId))
	}
	if workerName != "" {
		fmt.Fprintf(&b, `, producedByWorkerName:%s`, langparser.QuoteString(workerName))
	}
	if partitionId != "" {
		fmt.Fprintf(&b, `, partitionId:%s`, langparser.QuoteString(partitionId))
	}
	if attachmentId != "" {
		fmt.Fprintf(&b, `, attachmentId:%s, mimeType:%s`, langparser.QuoteString(attachmentId), langparser.QuoteString(workerMimeType(title)))
	}
	b.WriteString(")")

	if _, err := i.engine.Execute(mutationCtx, b.String()); err != nil {
		if i.logger != nil {
			i.logger.Warn("worker integration: generatedOutput promotion failed",
				"path", path, "owner_user_id", ownerUserId, "error", err)
		}
	}
}

func (i *Integration) handleListWorkers(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if i.registry == nil {
		return nil, fmt.Errorf("worker integration: registry not configured")
	}
	// Whose machines are listed is the caller's own unless the context may
	// act for another user (memql.CallOwner).
	owner, err := memql.CallOwner(ctx, "listWorkers", asString(args["ownerUserId"]))
	if err != nil {
		return nil, err
	}
	if owner == "" {
		return nil, fmt.Errorf("worker integration: ownerUserId required")
	}
	out := make([]map[string]any, 0)
	for _, w := range i.registry.WorkersForUser(owner) {
		entry := map[string]any{
			"registrationId": w.RegistrationId,
			"name":           w.Name,
			"capabilities":   w.Capabilities,
			"buildTag":       w.BuildTag,
			"version":        w.Version,
			"connectedAt":    w.ConnectedAt.UTC().Format(time.RFC3339Nano),
			"lastSeenAt":     w.LastSeenAt.UTC().Format(time.RFC3339Nano),
		}
		// Structured per-action capability self-description
		// (memql#1330). Present only when the worker sent one at
		// registration; older workers list without it.
		if w.CapabilityDescriptor != nil {
			entry["capabilityDescriptor"] = w.CapabilityDescriptor.AsMap()
		}
		out = append(out, entry)
	}
	payload, _ := json.Marshal(out)
	return []memorynodes.MemoryNode{{
		ID:        fmt.Sprintf("worker-list:%d", time.Now().UnixNano()),
		Concept:   "integration:worker:list",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}}, nil
}

// handleStatus probes the same shared fleet that dispatch uses. Connectivity
// is not permission, and headless availability does not imply desktop control.
func (i *Integration) handleStatus(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	owner, err := memql.CallOwner(ctx, "workerStatus", asString(args["ownerUserId"]))
	if err != nil {
		return nil, err
	}
	if owner == "" {
		return nil, fmt.Errorf("worker integration: ownerUserId required")
	}
	availability, err := i.dispatcher.Router().Availability(ctx, owner)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(availability)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{
		ID:      fmt.Sprintf("worker-status:%d", time.Now().UnixNano()),
		Concept: "integration:worker:status", Type: memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(), Payload: payload,
	}}, nil
}

// handleRequestScope parks owned work on the shared Nexus approval inbox.
func (i *Integration) handleRequestScope(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	// The consent card asks the OWNER, and the approval is written as them, so the
	// owner is the caller unless the context may act for another user
	// (memql.CallOwner) -- decided first, before anything else is consulted.
	ownerUserId, err := memql.CallOwner(ctx, "requestComputerUseScope", asString(args["ownerUserId"]))
	if err != nil {
		return nil, err
	}
	if i.engine == nil {
		return nil, fmt.Errorf("worker integration: engine not configured")
	}
	intent := strings.TrimSpace(asString(args["intent"]))
	scope := strings.TrimSpace(asString(args["requestedScope"]))
	summary := strings.TrimSpace(asString(args["summary"]))
	agentId := strings.TrimSpace(asString(args["agentId"]))
	if intent == "" || scope == "" || summary == "" {
		return nil, fmt.Errorf("worker integration: intent, requestedScope, and summary are all required")
	}
	// `interact` is accepted for backward compat with older agents
	// + persisted Plans, but normalises to `full` so downstream
	// scope-allows comparisons see the simplified two-tier model.
	switch scope {
	case "observe", "full":
		// pass through
	case "interact":
		scope = "full"
	default:
		return nil, fmt.Errorf("worker integration: requestedScope must be observe or full (got %q)", scope)
	}
	if agentId == "" || strings.TrimSpace(ownerUserId) == "" {
		return nil, fmt.Errorf("worker integration: agentId and ownerUserId required (auto-injection failed)")
	}

	// The card names a selected machine. Bind the scope before asking so a
	// later connection or routing change cannot redirect the person's approval.
	//
	// The capability asked for here is HEADLESS rather than COMPUTERUSE, and
	// deliberately: the card is about a SCOPE, not a single action, and both
	// scopes span actions on either capability (`full` covers exec, which is
	// headless, and mouse_click, which is not). HEADLESS is mandatory on every
	// registration, so it names the widest true set and lets requireLabels do
	// the narrowing. Choosing COMPUTERUSE here would silently drop a
	// headless-only machine out of a sentence that claims to describe all of
	// them.
	requireLabels := LabelsFromArgs(args["requireLabels"])
	target := ""
	registrationID := ""
	if i.dispatcher != nil {
		plan, err := i.dispatcher.Router().Plan(ctx, ownerUserId, workerservice.CapabilityHeadless, requireLabels, nil)
		if err != nil {
			return nil, err
		}
		if err := requireSingleComputerTarget(plan); err != nil {
			return nil, err
		}
		// Keep a legacy desktop/session approval on the same selected machine
		// even if another machine connects before the person answers it.
		candidates := append(append([]Candidate(nil), plan.Candidates...), plan.OfflineCandidates...)
		if len(candidates) == 0 || candidates[0].MachineId == "" {
			return nil, computerPermissionInputError("requireLabels", "No eligible computer matches this selection. Check workerStatus and select an enrolled machine before requesting access.")
		}
		if requireLabels == nil {
			requireLabels = map[string]string{}
		}
		requireLabels["machineId"] = candidates[0].MachineId
		registrationID = candidates[0].RegistrationId
		target = i.dispatcher.ConsentCardTarget(ctx, ownerUserId, workerservice.CapabilityHeadless, requireLabels, nil)
	}
	if target != "" && args["operation"] == nil {
		summary = strings.TrimRight(summary, " .") + ". Runs " + target + "."
	}
	// Never interpret a missing exact operation as a broader session request.
	// In particular, doing so skips saved directory/command grants and parks
	// otherwise authorized work on a redundant approval. The model must repair
	// its arguments before we write any approval or pause the run.
	sessionKind := asString(args["sessionKind"])
	if _, supplied := args["operation"]; supplied {
		if sessionKind != "" {
			return nil, computerPermissionInputError("sessionKind", "Supply operation or sessionKind, not both. Directory reads and commands require operation with exact args.")
		}
	} else {
		switch sessionKind {
		case "desktop", "file_write", "http":
			// These actions use the existing, expiring run-scoped contract.
			if sessionKind == "file_write" && scope != "full" {
				return nil, computerPermissionInputError("requestedScope", "Writing files requires requestedScope=full. Directory reads require an exact operation instead of a file_write session.")
			}
		default:
			return nil, computerPermissionInputError("operation", "Supply operation={tool: workerHost, action: fs_list, args: {path: <absolute directory>}, directory: <same absolute directory>} for a directory listing. Reads (fs_read/fs_list/fs_stat) and exec require an exact operation so saved permissions can be checked. Only desktop interaction, fs_write or http_fetch may explicitly use sessionKind=desktop, file_write or http. Omitting operation does not request a session.")
		}
	}

	rc, ok := common.RunFromContext(ctx)
	if !ok || rc.RunId == "" || memql.BareShortId(rc.OwnerUserId) != memql.BareShortId(ownerUserId) || i.ScopeRequester == nil {
		return nil, fmt.Errorf("computer access requires an owned work run with durable approvals")
	}
	subject := map[string]any{"agentId": agentId, "scope": scope, "requireLabels": requireLabels, "intent": intent, "summary": summary, "target": target}
	if i.dispatcher != nil {
		if checker, ok := i.dispatcher.permissions.(goalMachineChecker); ok {
			planID, err := checker.GoalMachinePlanID(ctx, ownerUserId, rc.RunId)
			if err != nil && !errors.Is(err, permission.ErrGoalReviewRequired) {
				return nil, err
			}
			if planID != "" || errors.Is(err, permission.ErrGoalReviewRequired) {
				// Bind an independent desktop/HTTP session or opaque command review
				// to this plan revision and exact device. A bounded action instead
				// uses the plan directly and can only expand via signed revision.
				subject["goalPlanApprovalId"], subject["registrationId"] = planID, registrationID
				operation, _ := args["operation"].(map[string]any)
				req := Request{OwnerUserId: ownerUserId, AgentId: agentId, RunId: rc.RunId, RequireLabels: requireLabels}
				if operation != nil {
					req.Tool, req.Action = asString(operation["tool"]), asString(operation["action"])
					req.Args, _ = operation["args"].(map[string]any)
					if permission.SupplementalKind(permissionRequest(req)) == "" {
						return i.goalMachineReviewResult(ctx, req, operation, target, requireLabels)
					}
				} else {
					operation = map[string]any{"sessionKind": sessionKind}
				}
				effect, err := i.dispatcher.PrepareGoalMachineEffect(ctx, ownerUserId, operation, requireLabels)
				if err != nil {
					return nil, err
				}
				reviewer, ok := i.dispatcher.permissions.(goalMachineReviewer)
				if !ok {
					return nil, fmt.Errorf("machine plan review is unavailable")
				}
				pending, err := reviewer.ReviewGoalEffect(ctx, ownerUserId, rc.RunId, effect)
				if err != nil {
					return nil, err
				}
				if pending != "" {
					return goalMachineStatusResult("awaiting_user", pending, rc.RunId, target, requireLabels), nil
				}
				if planID == "" {
					return nil, fmt.Errorf("the signed goal plan changed; retry this machine request")
				}

			}
		}
	}
	approvalID := ""
	if raw, supplied := args["operation"]; supplied {
		operation, typed := raw.(map[string]any)
		if !typed {
			return nil, computerPermissionInputError("operation", "computer permission operation must be an object")
		}
		if i.dispatcher == nil {
			return nil, fmt.Errorf("computer routing is unavailable")
		}
		permission, existing, err := i.dispatcher.prepareComputerPermission(ctx, ownerUserId, agentId, rc.RunId, operation, requireLabels)
		if err != nil {
			return nil, err
		}
		// Older agents recognize only scope and would otherwise widen this exact
		// receipt during a rolling upgrade. Typed authority lives solely below.
		delete(subject, "scope")
		subject["computerPermission"] = permission.Map()
		subject["target"] = permission.MachineLabel
		target = permission.MachineLabel
		if existing != nil {
			approvalID = existing.ID
		}
	} else {
		subject["sessionKind"] = sessionKind
		subject["sessionScope"] = scope
		// Previous replicas only understand scope. Omit it so they refuse a
		// narrowed session instead of widening it during a rolling upgrade.
		delete(subject, "scope")
		// Only a saved, still-unexecuted native call can receive feedback
		// without replanning. This witness conveys no computer permission.
		subject, err = i.engine.BindWorkScopeCheckpoint(ctx, args, subject)
		if err != nil {
			return nil, err
		}
	}
	var destinationChange *memql.ExecutionDestinationRequired
	checkDestination := func() error {
		if i.dispatcher != nil && i.dispatcher.destination != nil {
			return i.dispatcher.destination.CheckExecutionDestination(ctx, rc.RunId, "computer")
		}
		return memql.CheckExecutionDestination(ctx, i.engine, rc.RunId, "computer")
	}
	if err := checkDestination(); err != nil {
		if !errors.As(err, &destinationChange) {
			return nil, err
		}
		subject["executionDestination"] = destinationChange.Subject()
		approvalID = "" // A saved command does not choose this goal's destination.
	}
	if approvalID == "" {
		approvalID, err = i.ScopeRequester(ctx, ownerUserId, rc.RunId, subject)
	}
	if err != nil {
		return nil, err
	}
	q, _ := langparser.RenderCall("workApprovalForOwner", map[string]any{"approvalId": approvalID})
	response, err := i.engine.Execute(memql.ContextWithFreshRead(ctx), "query "+q)
	if err != nil {
		return nil, err
	}
	status := "awaiting_user"
	for _, row := range memql.MaterializeRows(response.OutputPayload()) {
		if row["decision"] == "approved" {
			status = "approved"
		}
		if row["decision"] == "rejected" {
			return nil, fmt.Errorf("computer access was declined")
		}
	}
	payload, _ := json.Marshal(map[string]any{"status": status, "runId": rc.RunId, "approvalId": approvalID, "requestedScope": scope, "target": target, "requireLabels": requireLabels})

	return []memorynodes.MemoryNode{{
		ID:        fmt.Sprintf("scope-elevation:%d", time.Now().UnixNano()),
		Concept:   "integration:worker:scopeElevation",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}}, nil
}

// withUserActor stamps a synthetic TokenInfo on ctx so engine
// mutations attribute their createdBy column to the named user.
// The agent-tool dispatch path doesn't carry the user's JWT
// through to per-tool context (cognition's forwarder builds a
// fresh context for the agent reply), and bare engine.Execute
// calls a mutation handler that requires an actor. Construct the
// minimum claims `mutationActor` reads (sub + email) keyed on the
// resolved owner so the mutation succeeds AND the createdBy
// stamp is meaningful for audit. Mirrors automations/executor.go's
// contextWithSystemActor pattern but scoped to a real user
// instead of a system identifier.
func withUserActor(ctx context.Context, ownerUserId string) context.Context {
	return auth.ContextWithUserActor(ctx, ownerUserId)
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// rawOrString tries to parse s as JSON so the result lands as a
// nested object rather than a quoted string. Falls back to the
// raw string when the parse fails.
func rawOrString(s string) any {
	if s == "" {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	return s
}
