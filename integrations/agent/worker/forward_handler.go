package worker

// The RECEIVING half of cross-node worker dispatch (memql#4352).
//
// This replica holds the machine's WorkerService stream. Another replica is
// serving a turn that needs it and has forwarded the dispatch here.
//
// WHAT THIS RE-CHECKS, AND WHAT IT DELIBERATELY DOES NOT.
//
// The consent gates -- per-task approval, the kill switch, standing scope, the
// safety classifier -- ran on the SENDER, before its router picked anything.
// Re-running them here would need the sender's plan and agent context, would
// answer the same question twice, and would create a second place for the
// answer to drift. They are not re-run.
//
// What IS re-checked is the pair of facts only this node can establish, and
// they are exactly the two ways a forward could otherwise be abused:
//
//   - THE MACHINE IS OWNED BY THE ASSERTED PRINCIPAL. Without this, a
//     compromised or buggy replica could name any registration id and reach a
//     machine belonging to somebody else. The owner comes from the verified
//     ForwardedAuthority, never from the envelope's owner_user_id field, which
//     is a hint used only to read the fleet.
//   - THE MACHINE IS NOT REVOKED. Revocation is a row, and rows are what the
//     sender read one heartbeat ago. This node reads it again at the moment of
//     dispatch, because "revoked while a turn was in flight" is precisely the
//     window that matters.
//
// And ONE consent rule IS re-run, because it needs nothing but the envelope:
// rule 0 (purposeBinding, #5494). workerHost.pipeline_step is a shell command
// the machine admits without a consent window, so it runs only under the
// pipeline purpose the envelope carries -- a sender that forwarded one without
// it is refused here rather than trusted to have checked.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/node"
	nodev1 "github.com/znasllc-io/memql/component/node/gen"
	workerservice "github.com/znasllc-io/memql/component/worker"
	permission "github.com/znasllc-io/memql/core/computerpermission"
	"github.com/znasllc-io/memql/core/id"
)

// ForwardHandler serves inbound WorkerForwardRequest envelopes.
type ForwardHandler struct {
	registry    *workerservice.Registry
	store       FleetStore
	logger      *slog.Logger
	permissions permission.Authority
	destination destinationChecker

	mu       sync.Mutex
	inflight map[string]context.CancelFunc

	// In-flight model calls, in their own table under their own lock, for
	// the reason ForwardRouter's twin states.
	modelMu       sync.Mutex
	modelInflight map[string]context.CancelFunc

	// In-flight pulls, in their own table again (epic memql#5103).
	modelPullMu       sync.Mutex
	modelPullInflight map[string]context.CancelFunc
	// Separate from the pull's for the same reason it is separate from the
	// call's: one map would let a probe's cancel reach a pull.
	modelProbeMu       sync.Mutex
	modelProbeInflight map[string]context.CancelFunc

	// In-flight app-door calls (the planner/app-source design, section 3a),
	// and the app door they run through. apps is nil on a replica with no
	// app door, which refuses every forwarded app call before start.
	appMu       sync.Mutex
	appInflight map[string]context.CancelFunc
	apps        AppCallServer

	// groups resolves the verified caller's ACTIVE groups for a machine lent
	// to a group (epic memql#5344). Nil is workerservice.CachedGroups --
	// THIS replica's membership source behind its per-person cache
	// (memql#5660), never anything the envelope says.
	groups workerservice.GroupResolver
}

// SetGroupResolver replaces how the receiver reads a caller's groups. Tests
// use it to say who is in which group; nil restores the installed source.
func (h *ForwardHandler) SetGroupResolver(fn workerservice.GroupResolver) {
	if h != nil {
		h.groups = fn
	}
}

// NewForwardHandler wraps this replica's registry and fleet store.
func NewForwardHandler(registry *workerservice.Registry, store FleetStore, logger *slog.Logger) *ForwardHandler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &ForwardHandler{
		registry:           registry,
		store:              store,
		logger:             logger,
		inflight:           make(map[string]context.CancelFunc),
		modelInflight:      make(map[string]context.CancelFunc),
		modelPullInflight:  make(map[string]context.CancelFunc),
		modelProbeInflight: make(map[string]context.CancelFunc),
		appInflight:        make(map[string]context.CancelFunc),
	}
	h.destination, _ = store.(destinationChecker)
	return h
}

// HandleForwardedRequest implements node.WorkerForwardHandler.
func (h *ForwardHandler) HandleForwardedRequest(
	ctx context.Context,
	req *nodev1.WorkerForwardRequest,
	send func(*nodev1.NodeServerMessage) error,
) {
	requestId := req.GetRequestId()
	cctx, cancel := context.WithCancel(ctx)
	h.mu.Lock()
	h.inflight[requestId] = cancel
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflight, requestId)
		h.mu.Unlock()
		cancel()
	}()

	authority := node.ForwardedAuthorityFromProto(req.GetAuthority())
	access, err := auth.VerifyForwardedAuthority(authority, time.Now())
	if err != nil {
		h.logger.Warn("worker forward: refused an envelope whose authority did not verify",
			"request_id", requestId, "registration_id", req.GetRegistrationId(), "error", err)
		// REFUSED BEFORE START: nothing was dispatched. The sender may try
		// another machine, which is the right outcome -- a bad assertion is a
		// fact about this hop, not about the user's fleet.
		h.sendRefusal(send, requestId, "forwarded_authority_refused", err.Error())
		return
	}
	cctx = auth.BindForwardedContext(cctx, authority.Principal().Claims, access, authority)

	owner := strings.TrimSpace(access.UserId)
	if owner == "" {
		h.sendRefusal(send, requestId, "forwarded_authority_refused",
			"the verified authority names no subject, so there is no owner to check the machine against")
		return
	}
	// The envelope's owner_user_id is a HINT and is checked against the
	// assertion rather than trusted. They disagree only if the sender is
	// confused or lying, and either way this dispatch does not run.
	if hint := strings.TrimSpace(req.GetOwnerUserId()); hint != "" && !sameSubject(hint, owner) {
		h.logger.Warn("worker forward: envelope owner does not match the verified authority",
			"request_id", requestId, "envelope_owner", hint, "authority_subject", owner)
		h.sendRefusal(send, requestId, "owner_mismatch",
			"the envelope's owner does not match the verified authority's subject")
		return
	}

	// RULE 0, re-decided from the envelope (purposeBinding): a pipeline_step
	// without the pipeline purpose, the purpose on any other action or naming
	// an agent, or a purpose nothing defines, runs nothing here.
	if code, msg := purposeBinding(req.GetPurpose(), req.GetTool(), req.GetAction(), req.GetAgentId()); code != "" {
		h.logger.Warn("worker forward: refused an envelope whose action does not belong to its purpose",
			"request_id", requestId, "purpose", req.GetPurpose(), "tool", req.GetTool(),
			"action", req.GetAction(), "error_code", code)
		h.sendRefusal(send, requestId, code, msg)
		return
	}

	registrationId := req.GetRegistrationId()
	if err := h.verifyDispatchRegistration(cctx, owner, registrationId, req.GetPurpose()); err != nil {
		h.sendRefusal(send, requestId, "registration_refused", err.Error())
		return
	}

	w := h.registry.WorkerById(registrationId)
	if w == nil {
		// The sender's row said this replica holds the stream; it does not any
		// more. Ordinary, and re-pickable.
		h.sendRefusal(send, requestId, "worker_disconnected",
			"this replica no longer holds a stream for that machine")
		return
	}
	if req.GetPurpose() != PurposeWorkbench && !sameSubject(w.OwnerUserId, owner) {
		// Belt and braces against a registry entry disagreeing with the row.
		h.sendRefusal(send, requestId, "owner_mismatch",
			"the connected machine is owned by a different user than the assertion names")
		return
	}
	innerArgs := map[string]any{}
	if raw := req.GetArgsJson(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &innerArgs); err != nil {
			// No worker slot was acquired and nothing has been sent.
			h.sendRefusal(send, requestId, "decode_args", err.Error())
			return
		}
	}

	// THE MACHINE'S CONSENT, re-read where it is dispatched (RULING R20). The
	// sender routed on the row; this replica holds the connection the machine
	// advertised its policy on, so this is where its own word is read.
	// Refused BEFORE START, so the sender moves the step on to a machine that
	// does consent.
	if req.GetPurpose() == PurposePipeline && !machineAllowsPipelines(w, innerArgs) {
		h.sendRefusal(send, requestId, codePipelinesNotAllowed, pipelinesNotAllowedWords("the machine"))
		return
	}

	if !machineSupportsFileRead(w, req.GetTool(), req.GetAction(), innerArgs) {
		h.sendRefusal(send, requestId, "unsupported_file_read", "Update MemQL Cockpit to use bounded ranges or search; no file read started.")
		return
	}

	if req.GetPurpose() == PurposeWorkbench && req.GetCapability() != WorkbenchCapability {
		h.sendRefusal(send, requestId, "workbench_admission_refused", "isolated workbench capacity is required")
		return
	}
	capability := req.GetCapability()
	timeout := time.Duration(req.GetTimeoutSec()) * time.Second
	if timeout <= 0 {
		timeout = workerservice.DispatchTimeoutDefault
	}
	dispatchCtx, dcancel := context.WithTimeout(cctx, timeout)
	defer dcancel()

	activity := beginMachineActivity(dispatchCtx, h.store, h.logger, w.OwnerUserId, req.GetRegistrationId(), "tool", req.GetTool()+"."+req.GetAction(), req.GetCorrelationId(), timeout)
	defer activity.interrupted(dispatchCtx)

	if err := w.Acquire(dispatchCtx, capability); err != nil {
		code := "worker_busy"
		if dispatchCtx.Err() != nil {
			code = ForwardCallerCancelled
		}
		h.sendRefusal(send, requestId, code, err.Error())
		return
	}
	defer w.Release(capability)
	// Capacity may have waited while the person revoked or cancelled this goal.
	dispatchRequest := Request{
		workbenchGeneration: req.GetWorkbenchGeneration(),
		Tool:                req.GetTool(),
		Action:              req.GetAction(),
		Purpose:             req.GetPurpose(),
		Args:                innerArgs,
		AgentId:             req.GetAgentId(),
		OwnerUserId:         owner,
		RunId:               req.GetRunId(),
		StepId:              req.GetStepId(),
		CorrelationId:       req.GetCorrelationId(),
	}
	if req.GetPurpose() == "" && req.GetRunId() != "" && h.destination != nil {
		if err := checkMachineDestination(dispatchCtx, h.destination, dispatchRequest, w.RegistrationId, w.LabelsSnapshot()["machineId"]); err != nil {
			h.sendRefusal(send, requestId, "execution_destination_requires_permission", err.Error())
			return
		}
	}
	if id := req.GetComputerPermissionId(); id != "" {
		dispatchRequest.computerPermission = &permission.Grant{ID: id}
	}
	if err := dispatchCtx.Err(); err != nil {
		h.sendRefusal(send, requestId, ForwardCallerCancelled, err.Error())
		return
	}
	if err := checkGoalMachineAdmission(dispatchCtx, h.permissions, h.store, dispatchRequest, w, capability); err != nil {
		h.sendRefusal(send, requestId, "goal_machine_review_required", err.Error())
		return
	}
	if dispatchRequest.computerPermission != nil {
		constraint, err := claimComputerPermission(dispatchCtx, h.permissions, dispatchRequest, w)
		if err != nil {
			h.sendRefusal(send, requestId, "computer_permission_refused", err.Error())
			return
		}
		dispatchRequest.computerConstraint = constraint
		dispatchRequest.computerOwner = w.OwnerUserId
	}
	if req.GetPurpose() == PurposeWorkbench {
		constraint, err := admitWorkbenchDispatch(dispatchCtx, h.store, w, dispatchRequest)
		if err != nil {
			h.sendRefusal(send, requestId, "workbench_admission_refused", err.Error())
			return
		}
		dispatchRequest.workbenchConstraint = constraint.Constraint
		dispatchCtx = workerservice.ContextWithToolSharing(dispatchCtx, constraint.Subjects)
	}
	envelope := buildToolDispatch(dispatchRequest, timeout)

	// THE CALLER MAY ALREADY HAVE GONE: the node layer ends this context when
	// the dispatch's cancel arrives, even one read before this goroutine ran.
	// Nothing has been sent to the machine yet, so that is a refusal before
	// start, not an exec for nobody.
	if err := dispatchCtx.Err(); err != nil {
		if releaseErr := releaseUnsentGoalClaim(dispatchCtx, h.permissions, dispatchRequest); releaseErr != nil {
			h.logger.Error("could not release unsent goal action", "error", releaseErr)
		}
		h.sendRefusal(send, requestId, ForwardCallerCancelled,
			"the caller gave up before the dispatch reached the machine: "+err.Error())
		return
	}

	// After dispatch, only the versioned worker contract's explicit admission
	// refusals prove nothing started. A mid-call disconnect remains uncertain.
	activity.running()
	res, err := w.DispatchWithStream(dispatchCtx, envelope, func(chunk *memqlv1.ToolStream) {
		h.relayChunk(send, requestId, chunk)
	})
	out := translateResult(envelope.GetCallId(), res, err)
	if releaseErr := releaseRefusedGoalClaim(dispatchCtx, h.permissions, dispatchRequest, out, err); releaseErr != nil {
		h.logger.Error("could not release refused goal action", "error", releaseErr)
	}
	if out.OK {
		activity.end("succeeded")
	} else if dispatchCtx.Err() != nil {
		activity.end("cancelled")
	} else {
		activity.end("failed")
	}
	h.send(send, &nodev1.WorkerForwardResponse{
		// The sender re-picks on this field alone, so it is true only where this
		// replica is CERTAIN nothing ran. refusedBeforeSend is that for the
		// owner's feature switch, whichever purpose asked: it comes from
		// admission, before the send. A call the switch cancelled while it ran
		// is a plain error and goes back false.
		RefusedBeforeStart: refusedBeforeSend(err) || pipelineRefusedBeforeStart(req.GetPurpose(), out, err) || workbenchRefusedBeforeStart(req.GetPurpose(), out, err),
		RequestId:          requestId,
		Ok:                 out.OK,
		OutputJson:         []byte(out.OutputJSON),
		ErrorCode:          out.ErrorCode,
		ErrorMessage:       out.ErrorMessage,
		BytesIn:            uint64(max(out.BytesIn, 0)),
		BytesOut:           uint64(max(out.BytesOut, 0)),
		OutputPreview:      out.OutputPreview,
	})
}

// verifyRegistration re-reads the row and refuses a machine that is not this
// owner's or that has been revoked.
//
// TOOL DISPATCH ONLY. It is deliberately NOT the model path's check: sharing a
// machine lends its GPU, not its shell, so `WorkerForward` stays owner-only
// and verifySharedRegistration beside it is what the model forward asks.
func (h *ForwardHandler) verifyRegistration(ctx context.Context, ownerUserId, registrationId string) error {
	_, err := h.ownedRegistration(ctx, ownerUserId, registrationId)
	return err
}

func (h *ForwardHandler) ownedRegistration(ctx context.Context, ownerUserId, registrationId string) (Candidate, error) {
	return ownedMachineRegistration(ctx, h.store, ownerUserId, registrationId)
}

func ownedMachineRegistration(ctx context.Context, store FleetStore, ownerUserId, registrationId string) (Candidate, error) {
	if store == nil {
		// No fleet store on this replica. The registry check below still
		// establishes ownership from the live stream, but revocation would go
		// unchecked -- so refuse rather than dispatch on a weaker check than
		// the one this function exists to perform.
		return Candidate{}, errNoFleetStore
	}
	machines, err := store.WorkersForOwner(ctx, ownerUserId)
	if err != nil {
		return Candidate{}, err
	}
	for _, m := range machines {
		if !sameRegistration(m.RegistrationId, registrationId) {
			continue
		}
		if !m.RevokedAt.IsZero() {
			return Candidate{}, errRegistrationRevoked
		}
		return m, nil
	}
	return Candidate{}, errRegistrationNotOwned
}

// verifySharedRegistration is verifyRegistration for a MODEL call, and the
// difference between the two is the whole of finding H-2 (epic memql#5327,
// design D10).
//
// The router picks a cluster-shared machine belonging to owner O for acting
// user U. The envelope then crosses to the replica holding O's stream, and
// this is the check it lands on. Before D10 the only check was
// `WorkersForOwner(U)`, which by construction cannot return O's machine -- so
// the receiver refused with errRegistrationNotOwned and the call died as
// `registration_refused`. Neither this file nor model_forward.go was touched
// when sharing landed, so the feature worked exactly when the stream happened
// to be local, which on the default two-replica topology is a coin toss.
//
// So: admit when the machine is the caller's OWN, or when it is unrevoked and
// lent to the caller -- to everyone, to them by name, or to a group they are
// in (epic memql#5344). The second arm resolves through SharedFleetStore --
// the SAME cross-owner read the router used to pick it, deliberately on a
// second interface so user-scoped paths cannot reach it -- and it is a narrow
// widening rather than a relaxed check: revocation, both halves of the
// consent, and the owner's identity are all still decided here.
//
// THE PERSON IS THE VERIFIED AUTHORITY'S SUBJECT, and their groups are read
// on THIS replica. Nothing in the envelope says who is in which group: a
// membership a sending replica asserted would be a claim, and the receiver
// re-decides everything it is able to re-decide.
//
// A replica with no SharedFleetStore answers exactly as it did before: only
// owned machines. That is the honest degradation, because a node that cannot
// make the cross-owner read cannot establish that anything was shared.
func (h *ForwardHandler) verifySharedRegistration(ctx context.Context, actingUserId, registrationId string) error {
	_, err := h.admitSharedRegistration(ctx, actingUserId, registrationId)
	return err
}

func (h *ForwardHandler) admitSharedRegistration(ctx context.Context, actingUserId, registrationId string) (workerservice.SharingSubjects, error) {
	_, subjects, err := h.admitSharedCandidate(ctx, actingUserId, registrationId)
	return subjects, err
}

func (h *ForwardHandler) admitSharedCandidate(ctx context.Context, actingUserId, registrationId string) (Candidate, workerservice.SharingSubjects, error) {
	ctx = memqlengine.ContextWithFreshRead(ctx)
	own, ownErr := h.ownedRegistration(ctx, actingUserId, registrationId)
	switch {
	case ownErr == nil:
		return own, workerservice.SharingSubjects{}, nil
	case errors.Is(ownErr, errRegistrationRevoked):
		// Their own machine, revoked. The shared arm cannot rescue that, and
		// saying "not shared with you" about somebody's own revoked machine
		// would send them to the wrong repair.
		return Candidate{}, workerservice.SharingSubjects{}, ownErr
	case errors.Is(ownErr, errNoFleetStore):
		return Candidate{}, workerservice.SharingSubjects{}, ownErr
	}

	shared, ok := h.store.(SharedFleetStore)
	if !ok {
		return Candidate{}, workerservice.SharingSubjects{}, ownErr
	}
	machines, err := shared.SharedInferenceWorkers(ctx)
	if err != nil {
		return Candidate{}, workerservice.SharingSubjects{}, err
	}
	// The groups come from THIS replica's membership cache unless a test set a
	// resolver: one read per person, reused until a membership or a group
	// changes anywhere in the mesh, and never for longer than
	// MembershipCacheTTL (memql#5660). A fresh Person per call used to read
	// them again for every call this receiver re-checked.
	groups := h.groups
	if groups == nil {
		groups = workerservice.CachedGroups
	}
	person := workerservice.NewPerson(ctx, actingUserId, groups)
	for _, m := range machines {
		if !sameRegistration(m.RegistrationId, registrationId) {
			continue
		}
		if !m.RevokedAt.IsZero() {
			return Candidate{}, workerservice.SharingSubjects{}, errRegistrationRevoked
		}
		if !m.ServesPerson(person) {
			return Candidate{}, workerservice.SharingSubjects{}, errRegistrationNotShared
		}
		return m, m.Sharing().SubjectsFor(person), nil
	}
	return Candidate{}, workerservice.SharingSubjects{}, ownErr
}

// ownerOfSharedMachine confirms that the LIVE registry entry for a machine
// names the same owner the shared row does (epic memql#5327, design D10).
//
// It exists because the registry's plain `w.OwnerUserId != owner` refusal is
// right for an owned call and wrong for a shared one -- on a shared call the
// connected machine belongs to somebody else by design. Dropping the check
// entirely would be the easy move and the wrong one: it is the only thing that
// notices the registry entry and the row disagreeing about whose machine this
// is, which is a crossed or stale entry rather than a sharing arrangement.
//
// So the question it asks is narrower than the one it replaces: not "is this
// the caller's machine" but "is the machine this replica is holding the same
// one the shared catalogue just described".
func (h *ForwardHandler) ownerOfSharedMachine(ctx context.Context, registrationId, registryOwner string) error {
	shared, ok := h.store.(SharedFleetStore)
	if !ok {
		return errRegistrationNotOwned
	}
	machines, err := shared.SharedInferenceWorkers(ctx)
	if err != nil {
		return err
	}
	for _, m := range machines {
		if !sameRegistration(m.RegistrationId, registrationId) {
			continue
		}
		if sameSubject(m.OwnerUserId, registryOwner) {
			return nil
		}
		return forwardRefusal("this replica's live registration for that machine names a different owner than the fleet row does")
	}
	return errRegistrationNotOwned
}

// forwardStreamChunk renders one machine chunk in the shape a forward relays
// it in -- the shape Request.OnStreamChunk takes on either path -- or nil for
// a payload the relay does not carry.
func forwardStreamChunk(requestId string, chunk *memqlv1.ToolStream) *nodev1.WorkerForwardStream {
	if chunk == nil {
		return nil
	}
	out := &nodev1.WorkerForwardStream{RequestId: requestId}
	switch payload := chunk.GetPayload().(type) {
	case *memqlv1.ToolStream_StdoutChunk:
		out.Payload = &nodev1.WorkerForwardStream_StdoutChunk{StdoutChunk: payload.StdoutChunk}
	case *memqlv1.ToolStream_StderrChunk:
		out.Payload = &nodev1.WorkerForwardStream_StderrChunk{StderrChunk: payload.StderrChunk}
	case *memqlv1.ToolStream_DataChunk:
		out.Payload = &nodev1.WorkerForwardStream_DataChunk{DataChunk: payload.DataChunk}
	default:
		return nil
	}
	return out
}

// relayChunk forwards one ToolStream chunk across the hop.
func (h *ForwardHandler) relayChunk(send func(*nodev1.NodeServerMessage) error, requestId string, chunk *memqlv1.ToolStream) {
	out := forwardStreamChunk(requestId, chunk)
	if out == nil {
		return
	}
	if err := send(&nodev1.NodeServerMessage{
		MessageId:   id.NewShortId(),
		CorrelateTo: requestId,
		Payload:     &nodev1.NodeServerMessage_WorkerForwardStream{WorkerForwardStream: out},
	}); err != nil {
		// A chunk that cannot be sent is dropped, not retried: the result
		// still carries the full output, and blocking the machine's recv
		// goroutine on a peer connection would be worse than losing a
		// progress update.
		h.logger.Debug("worker forward: stream chunk send failed",
			"request_id", requestId, "error", err)
	}
}

// CancelForwardedRequest implements node.WorkerForwardHandler.
func (h *ForwardHandler) CancelForwardedRequest(_ context.Context, requestId string) {
	h.mu.Lock()
	cancel, ok := h.inflight[requestId]
	if ok {
		delete(h.inflight, requestId)
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// sendRefusal answers with refused_before_start TRUE. Every caller of this
// function is a path where the dispatch demonstrably did not reach the
// machine; a path where it might have must use send() directly.
func (h *ForwardHandler) sendRefusal(send func(*nodev1.NodeServerMessage) error, requestId, code, msg string) {
	h.send(send, &nodev1.WorkerForwardResponse{
		RequestId:          requestId,
		ErrorCode:          code,
		ErrorMessage:       msg,
		RefusedBeforeStart: true,
	})
}

func (h *ForwardHandler) send(send func(*nodev1.NodeServerMessage) error, resp *nodev1.WorkerForwardResponse) {
	if err := send(&nodev1.NodeServerMessage{
		MessageId:   id.NewShortId(),
		CorrelateTo: resp.GetRequestId(),
		Payload:     &nodev1.NodeServerMessage_WorkerForwardResponse{WorkerForwardResponse: resp},
	}); err != nil {
		h.logger.Warn("worker forward: response send failed",
			"request_id", resp.GetRequestId(), "error_code", resp.GetErrorCode(), "error", err)
	}
}

// sameSubject compares two ids that may be spelled canonically
// (`v1:identity:user:abc`) on one side and bare (`abc`) on the other. The
// engine bare-ifies on egress and canonicalizes on write, so both spellings
// are in play on any given comparison -- see docs/public/concepts/identifiers.md.
//
// It compares PEOPLE, by component/worker.SameSubjectId's rule, never by the
// text after the last colon: that read `system:automation:ana` as `ana`.
// Registration ids keep that rule, through sameRegistration.
func sameSubject(a, b string) bool {
	return workerservice.SameSubjectId(a, b)
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, ":"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// The refusals verifyRegistration can produce. Each is a REFUSAL BEFORE START.
var (
	errNoFleetStore         = forwardRefusal("no fleet store on this replica, so the machine's revocation cannot be checked")
	errRegistrationRevoked  = forwardRefusal("that machine has been revoked")
	errRegistrationNotOwned = forwardRefusal("that machine is not registered to the asserted owner")
	// errRegistrationNotShared is the MODEL path's own refusal (epic
	// memql#5327, design D10). It is a separate sentence from "not registered
	// to the asserted owner" because it leads somewhere else: that one says
	// the machine is not yours and this one says it is somebody else's and
	// they have not offered it, which is a thing its owner can change.
	errRegistrationNotShared = forwardRefusal("that machine belongs to somebody else and is not lent to you")
)

type forwardRefusal string

func (e forwardRefusal) Error() string { return string(e) }

func (h *ForwardHandler) verifyDispatchRegistration(ctx context.Context, owner, registration, purpose string) error {
	if purpose == PurposeWorkbench {
		_, err := admittedWorkbench(ctx, h.store, owner, registration)
		return err
	}
	return h.verifyRegistration(ctx, owner, registration)
}
