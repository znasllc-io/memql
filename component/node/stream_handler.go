package node

import (
	"context"
	"io"
	"log/slog"
	"time"

	nodev1 "github.com/znasllc-io/memql/component/node/gen"
	"github.com/znasllc-io/memql/core/id"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// AiForwardHandler is the worker-side entry point for a forwarded AI /
// voice request. The nodeService invokes it when an inbound
// NodeClientMessage carries an AiForwardRequest. The handler reads the
// request, dispatches to the appropriate local AI handler, and uses
// `send` to deliver each response back to the originating BFF wrapped
// in an AiForwardResponse.
//
// Left as an interface (rather than concrete type) to keep component/node/
// independent of component/grpc/. The gRPC service registers a concrete
// implementation via SetAiForwardHandler during bootstrap.
type AiForwardHandler interface {
	HandleForwardedRequest(ctx context.Context, req *nodev1.AiForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedRequest(ctx context.Context, requestId string)
}

// AiForwardResponseSink is the BFF-side receiver for responses to
// forwards originated here. Each inbound AiForwardResponse on a peer
// connection is routed through this sink (registered via
// SetAiForwardResponseSink). On the gRPC side an AiForwardRouter
// satisfies this contract.
type AiForwardResponseSink interface {
	Dispatch(resp *nodev1.AiForwardResponse)
}

// WorkbenchForwardHandler is the workbench-node-side entry point
// for a forwarded workbench dispatch. The nodeService invokes it
// when an inbound NodeClientMessage carries a WorkbenchForwardRequest.
// Single round-trip semantics (no streaming): the handler executes
// the action, builds a response, and uses `send` to deliver exactly
// one WorkbenchForwardResponse back to the originating agent node.
//
// Left as an interface so component/node/ stays independent of the
// concrete workbench integration. The workbench node-type build's
// transport wires a concrete implementation via SetWorkbenchHandler.
type WorkbenchForwardHandler interface {
	HandleForwardedRequest(ctx context.Context, req *nodev1.WorkbenchForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedRequest(ctx context.Context, requestId string)
}

// WorkbenchForwardResponseSink is the agent-side receiver for
// responses to workbench dispatches originated here. Each inbound
// WorkbenchForwardResponse on a peer connection is routed through
// this sink. The agent-side WorkbenchForwardRouter satisfies this.
type WorkbenchForwardResponseSink interface {
	Dispatch(resp *nodev1.WorkbenchForwardResponse)
}

// WorkerForwardHandler is the agent-replica-side entry point for a dispatch
// forwarded from ANOTHER agent replica (memql#4352). A cockpit machine's
// WorkerService stream terminates on exactly one replica; the turn wanting to
// use it is served wherever the mesh routed the request. This is how the two
// are joined.
//
// Left as an interface so component/node stays independent of the concrete
// worker integration, which is build-tagged `agent`. The agent binary's
// cluster wiring installs a concrete implementation via
// SetWorkerForwardHandler; every other node type leaves it nil and answers a
// forward with a transport error rather than dropping it -- the sender is
// parked on the reply, and a dropped message turns "this node cannot serve
// that machine" into a hang.
type WorkerForwardHandler interface {
	HandleForwardedRequest(ctx context.Context, req *nodev1.WorkerForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedRequest(ctx context.Context, requestId string)
	// HandleForwardedModelCall is the same hop for a ModelCall (epic
	// memql#4676). It lives on this interface rather than a parallel one
	// because it is the same subsystem answering about the same machines
	// through the same install point -- a second interface would be a
	// second thing for a node's cluster wiring to forget to install, and
	// forgetting it presents as "that model is offline" on exactly half
	// the requests.
	HandleForwardedModelCall(ctx context.Context, req *nodev1.ModelForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedModelCall(ctx context.Context, requestId string)
	// HandleForwardedModelPull is the same hop for a model pull (epic
	// memql#5103). It joins this interface for the reason the ModelCall
	// half did -- one subsystem, one install point -- and the cost of
	// getting that wrong is worse here: a pull is named by a PERSON who
	// pressed a button on one machine's page, so a hop that is not wired
	// does not degrade to another machine, it simply refuses.
	HandleForwardedModelPull(ctx context.Context, req *nodev1.ModelPullForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedModelPull(ctx context.Context, requestId string)
	// HandleForwardedModelProbe is the same hop for a model probe (epic
	// memql#5146). It joins here for the reason the pull did, and the cost of
	// an unwired hop is the same shape: a probe names ONE machine, because a
	// measurement of a different machine answers a question nobody asked, so an
	// unwired hop does not degrade -- it refuses.
	HandleForwardedModelProbe(ctx context.Context, req *nodev1.ModelProbeForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedModelProbe(ctx context.Context, requestId string)
	// HandleForwardedAppCall is the same hop for one app-door call -- a chat,
	// structured or vision turn answered by a signed-in Claude Code or Codex
	// (the planner/app-source design, section 3a). It joins this interface
	// for the ModelCall half's reason: the same subsystem answering about the
	// same machines through the same install point. An unwired hop refuses
	// before start, so the caller's chain moves on to its next source.
	HandleForwardedAppCall(ctx context.Context, req *nodev1.AppCallForwardRequest, send func(*nodev1.NodeServerMessage) error)
	CancelForwardedAppCall(ctx context.Context, requestId string)
	// HandleForwardedAppSignIn tells the machine one Fleet sign-in action. It joins
	// here for the ModelCall half's reason: one install point for one subsystem.
	HandleForwardedAppSignIn(ctx context.Context, req *nodev1.AppSignInForwardRequest, send func(*nodev1.NodeServerMessage) error)
}

// WorkerForwardResponseSink is the originating replica's receiver for replies
// to worker dispatches it forwarded. Both the single response and the streamed
// chunks route through it, keyed by request_id.
type WorkerForwardResponseSink interface {
	Dispatch(resp *nodev1.WorkerForwardResponse)
	DispatchStream(chunk *nodev1.WorkerForwardStream)
	// The ModelCall half of the same hop (epic memql#4676).
	DispatchModel(resp *nodev1.ModelForwardResponse)
	DispatchModelDelta(delta *nodev1.ModelForwardDelta)
	// The model-pull half (epic memql#5103).
	DispatchModelPull(resp *nodev1.ModelPullForwardResponse)
	DispatchModelPullProgress(p *nodev1.ModelPullForwardProgress)
	// The model-probe half (epic memql#5146).
	DispatchModelProbe(resp *nodev1.ModelProbeForwardResponse)
	DispatchModelProbeProgress(p *nodev1.ModelProbeForwardProgress)
	// The app-door call half (the planner/app-source design, section 3a).
	DispatchAppCall(resp *nodev1.AppCallForwardResponse)
	// The app sign-in half: the machine was told, or why not.
	DispatchAppSignIn(resp *nodev1.AppSignInForwardResponse)
}

// DeployControlForwardHandler is the identity-node-side entry point for a
// forwarded deploy-control call (memql#3380). The nodeService invokes it when
// an inbound NodeClientMessage carries a DeployControlForwardRequest. Single
// round-trip semantics: the handler verifies the caller's forwarded authority,
// dispatches the bridged envelope into the local DeployControlService, and
// uses `send` to deliver exactly one DeployControlForwardResponse back to the
// originating node.
//
// Left as an interface so component/node/ stays independent of
// component/grpc/ and component/deploycontrol/. The identity binary's cluster
// wiring installs a concrete implementation via SetDeployControlForwardHandler.
type DeployControlForwardHandler interface {
	HandleForwardedRequest(ctx context.Context, req *nodev1.DeployControlForwardRequest, send func(*nodev1.NodeServerMessage) error)
}

// DeployControlForwardResponseSink is the originating-node-side receiver for
// replies to deploy-control forwards started here. Each inbound
// DeployControlForwardResponse on a peer connection is routed through this
// sink; the bff-side DeployControlForwardRouter satisfies it.
type DeployControlForwardResponseSink interface {
	Dispatch(resp *nodev1.DeployControlForwardResponse)
}

// nodeService implements the NodeService gRPC server.
type nodeService struct {
	nodev1.UnimplementedNodeServiceServer

	logger                   *slog.Logger
	identity                 *Identity
	peerManager              *PeerManager
	aiForwardHandler         AiForwardHandler             // worker-side handler; nil on BFF binaries
	aiForwardResponse        AiForwardResponseSink        // BFF-side response sink; nil on worker binaries
	workbenchForwardHandler  WorkbenchForwardHandler      // workbench-side handler; nil on non-workbench binaries
	workbenchForwardResponse WorkbenchForwardResponseSink // agent-side response sink; nil on non-agent binaries
	workerForwardHandler     WorkerForwardHandler         // agent-side handler for machines whose stream we hold; nil off the agent build
	workerForwardResponse    WorkerForwardResponseSink    // agent-side sink for replies to forwards we sent
	// deployControlForwardHandler serves inbound deploy-control forwards
	// (memql#3380). Non-nil only on the identity node, the only node that
	// carries a DeployControlService.
	deployControlForwardHandler DeployControlForwardHandler
	// forwards is the table of worker-family forwarded calls this replica is
	// serving, registered on the receive loop so a cancel always finds its
	// call (forward_inflight.go). Usable as a zero value.
	forwards forwardCalls
}

// Stream handles a bidirectional streaming connection from a peer node.
func (s *nodeService) Stream(stream nodev1.NodeService_StreamServer) error {
	// First message must be NodeHello
	firstMsg, err := stream.Recv()
	if err != nil {
		return err
	}

	hello := firstMsg.GetNodeHello()
	if hello == nil {
		return stream.Send(&nodev1.NodeServerMessage{
			MessageId: id.NewShortId(),
			Payload: &nodev1.NodeServerMessage_NodeShutdown{
				NodeShutdown: &nodev1.NodeShutdown{
					Reason:       "first message must be NodeHello",
					GraceSeconds: 0,
				},
			},
		})
	}

	peerId := hello.NodeId
	peerType := hello.NodeType

	// Cross-check NodeHello against the verified node-class token's
	// binding (#105). When the auth interceptor is installed, every
	// stream carries a (boundNodeId, boundNodeType) tuple extracted
	// from the JWT's `node_id` / `node_type` claims; the NodeHello
	// the peer announces must match. A token minted for nodeId=A
	// cannot drive a stream that NodeHello's as nodeId=B. When the
	// interceptor isn't wired the binding is absent and we accept
	// whatever the peer claims (legacy behavior).
	if boundId, boundType, ok := NodeBindingFromContext(stream.Context()); ok {
		if peerId != boundId || peerType != boundType {
			s.logger.Warn("node hello rejected: token binding mismatch",
				"hello_id", peerId,
				"hello_type", peerType,
				"bound_id", boundId,
				"bound_type", boundType,
			)
			return stream.Send(&nodev1.NodeServerMessage{
				MessageId: id.NewShortId(),
				Payload: &nodev1.NodeServerMessage_NodeShutdown{
					NodeShutdown: &nodev1.NodeShutdown{
						Reason:       "NodeHello.NodeId / NodeType does not match the verified token's binding",
						GraceSeconds: 0,
					},
				},
			})
		}
	}

	s.logger.Info("peer connected",
		"peer_id", peerId,
		"peer_type", peerType,
		"peer_address", hello.Address,
		"peer_version", hello.Version,
	)

	// Serialize every outbound Send on this stream. Heartbeats and forward
	// replies share the stream; concurrent Send is undefined in gRPC and
	// presents in prod as context.Canceled mesh flaps under Ask load.
	out := serializeStream(stream)

	// Register the peer. This is a direct inbound stream, so the peer is
	// monitored for liveness: this node's checkLiveness will trip
	// degraded/offline if heartbeats stop arriving.
	peerInfo := &nodev1.PeerInfo{
		NodeId:       peerId,
		NodeType:     peerType,
		Address:      hello.Address,
		Health:       nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY,
		Capabilities: hello.Capabilities,
		Labels:       hello.Labels,
	}
	s.peerManager.RegisterMonitored(peerInfo)

	// THE PUSH HALF OF THIS STREAM (memql#5338, D1). Until this existed the
	// server side only ever answered -- heartbeats, the welcome, forward
	// replies -- so a node that nobody dials heard no broadcast at all.
	// Registered BEFORE the welcome goes out, so by the time the peer binds its
	// own side of the stream this side can already push; drained only AFTER the
	// welcome is sent, so the handshake reply is always the first message and
	// anything queued in between waits in the outbox. Released when the receive
	// loop below ends, and only this stream (compare-and-delete), so a late end
	// cannot release the replacement a reconnect put in its place.
	inbound := newInboundStream(peerId, out.Send, s.logger)
	s.peerManager.attachInbound(peerId, inbound)
	defer func() {
		s.peerManager.detachInbound(peerId, inbound)
		inbound.close()
	}()

	// Send NodeWelcome with the server's own identity + peer table.
	// NodeWelcome.node_id is the SERVER's ID -- the client already
	// knows its own, but it needs the server's so it can register the
	// server as a peer (see parent_connector / worker_dialer's
	// NodeWelcome handling).
	welcome := &nodev1.NodeServerMessage{
		MessageId:   id.NewShortId(),
		CorrelateTo: firstMsg.MessageId,
		Payload: &nodev1.NodeServerMessage_NodeWelcome{
			NodeWelcome: &nodev1.NodeWelcome{
				NodeId:   s.identity.ID,
				NodeType: string(s.identity.Type),
				Peers:    s.peerManager.PeerInfoList(),
			},
		},
	}
	if err := out.Send(welcome); err != nil {
		// NodeWelcome failed before the peer was fully integrated. This is
		// the only case where immediate Remove is correct: the handshake
		// never completed, so other peers don't know about this one yet.
		s.peerManager.Remove(peerId)
		return err
	}

	go inbound.run()

	// Announce the new peer to existing peers via PeerIntroduction
	s.broadcastPeerIntroduction([]*nodev1.PeerInfo{peerInfo}, false)

	// Per-stream heartbeat: keeps the child's read-liveness watchdog fed
	// (memql#1388). Must share out's Send mutex with every forward reply.
	stopHB := make(chan struct{})
	defer close(stopHB)
	go s.serverHeartbeatLoop(out, stopHB)

	// Enter bidirectional message loop.
	//
	// On stream exit we deliberately do NOT Remove the peer and do NOT
	// broadcast a PeerIntroduction(removal=true). Transient stream drops
	// (network hiccup, gRPC keepalive timeout, client restart) are
	// indistinguishable from real departures at this point, and eagerly
	// removing on every drop creates three concrete problems:
	//
	//  1. The peer entry vanishes from THIS node's routing table, so any
	//     event forwarded via AllPeers()/ByType() during the reconnect
	//     window silently skips the peer. Observed live: cognition-emitted
	//     v1:cognition:client:tool:request events never reached BFF when
	//     cognition's ParentConnector stream flapped, even though BFF's
	//     own outbound WorkerDialer connection to cognition was fine --
	//     BFF had removed its cognition entry based on the inbound drop.
	//  2. The PeerIntroduction(removal=true) broadcast cascades the same
	//     deletion to every sibling, so a transient drop ripples through
	//     the mesh and every node loses its routing entry until the peer
	//     finishes reconnecting.
	//  3. If BFF has an independent outbound connection to the dropped
	//     peer (worker_dialer), that connection stays alive but unusable
	//     because the peer entry is gone.
	//
	// Correct behavior: leave the entry. The liveness checker (peer.go
	// checkLiveness) owns the "really gone" decision and will transition
	// the peer to OFFLINE + remove it after offlineTimeout if heartbeats
	// stop arriving -- or, for a peer whose last heartbeat said DRAINING or
	// STOPPED, remove it with no transition at all. That's the single
	// authoritative source of truth for peer lifecycle, instead of every
	// transient stream exit racing it.
	defer func() {
		s.logger.Info("peer disconnected",
			"peer_id", peerId,
			"peer_type", peerType,
			"note", "entry retained; liveness checker owns eventual removal",
		)
	}()

	for {
		msg, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		s.handleMessage(peerId, msg, out)
	}
}

// serverHeartbeatLoop emits a NodeServerMessage{Heartbeat} on the
// configured interval for the lifetime of a peer stream. Returns when
// stop is closed (the outer Stream handler returns) or the send fails.
// Send errors are tolerated -- the client-side recv will see the same
// error and trigger its own reconnect.
func (s *nodeService) serverHeartbeatLoop(stream nodev1.NodeService_StreamServer, stop <-chan struct{}) {
	interval := s.peerManager.HeartbeatInterval()
	if interval <= 0 {
		return
	}
	// Send one immediately so the peer's LastSeen is refreshed on
	// NodeWelcome and every interval thereafter.
	if err := stream.Send(buildServerHeartbeat(s.selfHealth())); err != nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := stream.Send(buildServerHeartbeat(s.selfHealth())); err != nil {
				return
			}
		}
	}
}

// selfHealth returns this node's self-asserted lifecycle health for gossip
// (memql#1268). Defaults to HEALTHY when no PeerManager/lifecycle is wired so
// the server heartbeat keeps its pre-lifecycle behaviour.
func (s *nodeService) selfHealth() nodev1.NodeHealthStatus {
	if s.peerManager == nil {
		return nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY
	}
	if lc := s.peerManager.Lifecycle(); lc != nil {
		return lc.Health()
	}
	return nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY
}

// buildServerHeartbeat constructs a NodeServerMessage{Heartbeat} for the
// server-side heartbeat ticker. Mirrors buildHeartbeatMessage but with
// the server-direction envelope type. health carries this node's
// self-asserted lifecycle health (memql#1268).
func buildServerHeartbeat(health nodev1.NodeHealthStatus) *nodev1.NodeServerMessage {
	if health == nodev1.NodeHealthStatus_NODE_HEALTH_UNSPECIFIED {
		health = nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY
	}
	return &nodev1.NodeServerMessage{
		MessageId: id.NewShortId(),
		Payload: &nodev1.NodeServerMessage_Heartbeat{
			Heartbeat: &nodev1.NodeHeartbeat{
				Ts:     timestamppb.New(time.Now()),
				Health: health,
			},
		},
	}
}

// handleMessage dispatches an incoming message by payload type.
func (s *nodeService) handleMessage(peerId string, msg *nodev1.NodeClientMessage, stream nodev1.NodeService_StreamServer) {
	switch payload := msg.Payload.(type) {

	case *nodev1.NodeClientMessage_Heartbeat:
		s.handleHeartbeat(peerId, payload.Heartbeat)

	case *nodev1.NodeClientMessage_PeerIntro:
		s.handlePeerIntroduction(payload.PeerIntro)

	case *nodev1.NodeClientMessage_SpawnRequest:
		s.handleSpawnRequest(peerId, payload.SpawnRequest, stream)

	case *nodev1.NodeClientMessage_EventForward:
		s.handleEventForward(peerId, payload.EventForward)

	case *nodev1.NodeClientMessage_CapabilityQuery:
		s.handleCapabilityQuery(peerId, payload.CapabilityQuery, stream)

	case *nodev1.NodeClientMessage_AiForwardRequest:
		s.handleAiForwardRequest(peerId, payload.AiForwardRequest, stream)

	case *nodev1.NodeClientMessage_AiForwardCancel:
		s.handleAiForwardCancel(peerId, payload.AiForwardCancel)

	case *nodev1.NodeClientMessage_WorkbenchForwardRequest:
		s.handleWorkbenchForwardRequest(peerId, payload.WorkbenchForwardRequest, stream)

	case *nodev1.NodeClientMessage_WorkbenchForwardCancel:
		s.handleWorkbenchForwardCancel(peerId, payload.WorkbenchForwardCancel)

	case *nodev1.NodeClientMessage_DeployControlForwardRequest:
		s.handleDeployControlForwardRequest(peerId, payload.DeployControlForwardRequest, stream)

	case *nodev1.NodeClientMessage_WorkerForwardRequest:
		s.handleWorkerForwardRequest(peerId, payload.WorkerForwardRequest, stream)

	case *nodev1.NodeClientMessage_WorkerForwardCancel:
		s.handleWorkerForwardCancel(peerId, payload.WorkerForwardCancel)

	case *nodev1.NodeClientMessage_ModelForwardRequest:
		s.handleModelForwardRequest(peerId, payload.ModelForwardRequest, stream)

	case *nodev1.NodeClientMessage_ModelForwardCancel:
		s.handleModelForwardCancel(peerId, payload.ModelForwardCancel)

	case *nodev1.NodeClientMessage_ModelPullForwardRequest:
		s.handleModelPullForwardRequest(peerId, payload.ModelPullForwardRequest, stream)

	case *nodev1.NodeClientMessage_ModelPullForwardCancel:
		s.handleModelPullForwardCancel(peerId, payload.ModelPullForwardCancel)
	case *nodev1.NodeClientMessage_ModelProbeForwardRequest:
		s.handleModelProbeForwardRequest(peerId, payload.ModelProbeForwardRequest, stream)
	case *nodev1.NodeClientMessage_ModelProbeForwardCancel:
		s.handleModelProbeForwardCancel(peerId, payload.ModelProbeForwardCancel)
	case *nodev1.NodeClientMessage_AppCallForwardRequest:
		s.handleAppCallForwardRequest(peerId, payload.AppCallForwardRequest, stream)
	case *nodev1.NodeClientMessage_AppCallForwardCancel:
		s.handleAppCallForwardCancel(peerId, payload.AppCallForwardCancel)
	case *nodev1.NodeClientMessage_AppSignInForwardRequest:
		s.handleAppSignInForwardRequest(peerId, payload.AppSignInForwardRequest, stream)

	default:
		s.logger.Debug("unhandled message type from peer",
			"peer_id", peerId,
			"message_id", msg.MessageId,
		)
	}
}

// handleHeartbeat updates the peer's liveness timestamp and health status.
// TouchPeer handles the DEGRADED/CONNECTING -> HEALTHY transition; any
// other peer-reported status (e.g. DRAINING) goes through UpdatePeerHealth
// so the transition fires through the StatusChangeHandler.
func (s *nodeService) handleHeartbeat(peerId string, hb *nodev1.NodeHeartbeat) {
	s.peerManager.TouchPeer(peerId)
	s.peerManager.UpdatePeerHealth(peerId, hb.Health)
}

// handlePeerIntroduction processes a peer table update from another node.
func (s *nodeService) handlePeerIntroduction(intro *nodev1.PeerIntroduction) {
	for _, peer := range intro.Peers {
		if peer.NodeId == s.identity.ID {
			continue // skip self
		}
		if intro.Removal {
			s.peerManager.Remove(peer.NodeId)
		} else {
			s.peerManager.Register(peer)
		}
	}
}

// handleSpawnRequest responds to a spawn request with an unsupported error.
// Spawn requests are no longer handled; container lifecycle is managed externally.
func (s *nodeService) handleSpawnRequest(peerId string, req *nodev1.SpawnRequest, stream nodev1.NodeService_StreamServer) {
	s.logger.Warn("spawn request not supported",
		"peer_id", peerId,
		"request_id", req.RequestId,
		"node_type", req.NodeType,
	)

	_ = stream.Send(&nodev1.NodeServerMessage{
		MessageId:   id.NewShortId(),
		CorrelateTo: req.RequestId,
		Payload: &nodev1.NodeServerMessage_SpawnResult{
			SpawnResult: &nodev1.SpawnResult{
				RequestId: req.RequestId,
				Success:   false,
				Error:     "spawn requests are not supported",
			},
		},
	})
}

// handleEventForward hands an event a peer sent up this stream to the
// bridge's one arrival path (PeerManager.receiveEvent -> ReceiveForward), which
// publishes it on the local bus once and relays it once (memql#5338, D3, D6).
//
// Without that handoff cross-node subscribers on this node never fire -- the
// event arrives in the networking layer and stops there. That was the
// concrete cause of "cognition receives the utterance event but
// handleUtteranceForCognition never runs."
//
// There is no ack. Nothing ever read one, in either direction, and once a
// stream carries events both ways an ack costs exactly what an event costs.
func (s *nodeService) handleEventForward(peerId string, evt *nodev1.EventForward) {
	s.logger.Debug("event forwarded from peer",
		"peer_id", peerId,
		"event_id", evt.GetEventId(),
		"topic", evt.GetTopic(),
		"hops", evt.GetHops(),
	)
	s.peerManager.receiveEvent(evt, peerId)
}

// handleCapabilityQuery responds to a capability lookup request.
func (s *nodeService) handleCapabilityQuery(peerId string, query *nodev1.CapabilityQuery, stream nodev1.NodeService_StreamServer) {
	peers := s.peerManager.ByCapability(query.CapabilityName)

	resp := &nodev1.CapabilityResponse{
		RequestId: query.RequestId,
		Available: len(peers) > 0,
	}

	if len(peers) > 0 {
		resp.NodeId = peers[0].Info.NodeId
		resp.Address = peers[0].Info.Address
	}

	_ = stream.Send(&nodev1.NodeServerMessage{
		MessageId:   id.NewShortId(),
		CorrelateTo: query.RequestId,
		Payload: &nodev1.NodeServerMessage_CapabilityResponse{
			CapabilityResponse: resp,
		},
	})
}

// broadcastPeerIntroduction sends a PeerIntroduction to all connected child nodes.
func (s *nodeService) broadcastPeerIntroduction(peers []*nodev1.PeerInfo, removal bool) {
	// This will be enhanced in later phases to broadcast to all connected peers
	_ = &nodev1.PeerIntroduction{
		Peers:   peers,
		Removal: removal,
	}
}

// SetAiForwardHandler installs the worker-side handler invoked for
// inbound AiForwardRequest messages. Left nil on BFF binaries (they
// don't execute forwards locally; they only originate them).
func (s *nodeService) SetAiForwardHandler(h AiForwardHandler) {
	s.aiForwardHandler = h
}

// SetAiForwardResponseSink installs the BFF-side sink for inbound
// AiForwardResponse messages. Left nil on worker binaries (they never
// receive responses; they only originate them).
func (s *nodeService) SetAiForwardResponseSink(sink AiForwardResponseSink) {
	s.aiForwardResponse = sink
}

// SetWorkbenchForwardHandler installs the workbench-side handler
// invoked for inbound WorkbenchForwardRequest messages. Left nil on
// non-workbench binaries.
func (s *nodeService) SetWorkbenchForwardHandler(h WorkbenchForwardHandler) {
	s.workbenchForwardHandler = h
}

// SetWorkbenchForwardResponseSink installs the agent-side sink for
// inbound WorkbenchForwardResponse messages. Left nil on
// non-agent / non-router binaries.
func (s *nodeService) SetWorkbenchForwardResponseSink(sink WorkbenchForwardResponseSink) {
	s.workbenchForwardResponse = sink
}

// SetDeployControlForwardHandler installs the identity-side handler invoked
// for inbound DeployControlForwardRequest messages (memql#3380). Left nil
// everywhere else -- the deploy-control service exists only on the identity
// node, and a node without it answers Unimplemented rather than pretending
// the surface exists.
func (s *nodeService) SetDeployControlForwardHandler(h DeployControlForwardHandler) {
	s.deployControlForwardHandler = h
}

// handleAiForwardRequest dispatches a forwarded AI/voice request to the
// registered handler and streams responses back on the peer's stream.
func (s *nodeService) handleAiForwardRequest(peerId string, req *nodev1.AiForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.aiForwardHandler == nil {
		s.logger.Warn("ai forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_AiForwardResponse{
				AiForwardResponse: &nodev1.AiForwardResponse{
					RequestId: req.GetRequestId(),
					Done:      true,
				},
			},
		})
		return
	}
	// Dispatch synchronously on the stream read loop so multi-envelope
	// flows (streaming transcription: Start / Chunk / End all share the
	// same request_id) see consistent ordering. The AI handlers spawn
	// their own worker goroutines for long-running work, so this does
	// not block the receive path for more than session setup (a few
	// tens of ms at worst).
	s.aiForwardHandler.HandleForwardedRequest(stream.Context(), req, stream.Send)
}

// handleAiForwardCancel forwards a cancel notification to the worker-side
// handler so it can release resources held for an in-flight request.
func (s *nodeService) handleAiForwardCancel(peerId string, cancel *nodev1.AiForwardCancel) {
	if cancel == nil || s.aiForwardHandler == nil {
		return
	}
	s.aiForwardHandler.CancelForwardedRequest(context.Background(), cancel.GetRequestId())
}

// handleWorkbenchForwardRequest dispatches an inbound workbench
// dispatch envelope to the configured local handler. Single
// request -> single response: the handler emits exactly one
// WorkbenchForwardResponse via `send` and returns. When no handler
// is configured (e.g. mis-typed node, missing wiring), responds
// with a `not_configured` error so the agent's tool loop fails
// fast instead of timing out.
func (s *nodeService) handleWorkbenchForwardRequest(peerId string, req *nodev1.WorkbenchForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workbenchForwardHandler == nil {
		s.logger.Warn("workbench forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_WorkbenchForwardResponse{
				WorkbenchForwardResponse: &nodev1.WorkbenchForwardResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    "not_configured",
					ErrorMessage: "workbench handler not configured on this node",
				},
			},
		})
		return
	}
	s.workbenchForwardHandler.HandleForwardedRequest(stream.Context(), req, stream.Send)
}

// handleWorkerForwardRequest dispatches an inbound worker dispatch to this
// replica's local handler (memql#4352).
//
// A node with no handler answers with a REFUSAL THAT SAYS NOTHING RAN. That
// field is not cosmetic: it is what lets the sender try its next candidate.
// Getting it wrong in the other direction -- reporting "nothing ran" for a call
// that did -- would run a side effect twice, so the only place it is set true
// is where the receiver is certain, and this path is one of them (there is no
// handler, so nothing was reached).
func (s *nodeService) handleWorkerForwardRequest(peerId string, req *nodev1.WorkerForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("worker forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_WorkerForwardResponse{
				WorkerForwardResponse: &nodev1.WorkerForwardResponse{
					RequestId:          req.GetRequestId(),
					ErrorCode:          "not_configured",
					ErrorMessage:       "no worker forward handler on this node",
					RefusedBeforeStart: true,
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE. A dispatch runs until the machine answers -- up to
	// the dispatch timeout -- and this function runs on the peer stream's
	// RECEIVE loop. Inline, one exec held that loop for its whole run: no
	// heartbeat, no event forward and no other request from this peer was
	// read, and neither was the WorkerForwardCancel for this very dispatch,
	// which arrives on the same stream. stream.Context() still bounds it: a
	// stream that ends takes the dispatch with it, because its answer has
	// nowhere left to go.
	s.serveForward(stream.Context(), forwardFamilyWorker, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedRequest(ctx, req, stream.Send)
	})
}

// serveForward registers one forwarded call HERE, on the receive loop, and
// runs it on its own goroutine under the context the registration returns.
//
// Registering before the goroutine exists is the point (forward_inflight.go):
// the call's cancel arrives right behind it on this same stream, and a cancel
// matched only against a table the handler fills from its own goroutine was
// lost whenever it was read first -- and the call then ran to its ceiling. A
// cancel that arrived even before the request keeps it from running at all.
func (s *nodeService) serveForward(base context.Context, family, peerId, requestId string, run func(ctx context.Context)) {
	ctx, end, ok := s.forwards.begin(base, family, peerId, requestId)
	if !ok {
		s.logger.Info("forwarded call not run: its cancel arrived first",
			"family", family, "peer_id", peerId, "request_id", requestId)
		return
	}
	go func() {
		defer end()
		run(ctx)
	}()
}

// handleWorkerForwardCancel stops in-flight work for a forwarded dispatch the
// originating replica has abandoned.
func (s *nodeService) handleWorkerForwardCancel(peerId string, cancel *nodev1.WorkerForwardCancel) {
	if s.workerForwardHandler == nil {
		return
	}
	s.logger.Debug("worker forward cancel", "peer_id", peerId, "request_id", cancel.GetRequestId())
	s.forwards.cancel(forwardFamilyWorker, peerId, cancel.GetRequestId())
	s.workerForwardHandler.CancelForwardedRequest(context.Background(), cancel.GetRequestId())
}

// handleModelForwardRequest dispatches an inbound model call to this replica's
// local handler (epic memql#4676).
//
// The no-handler answer is a REFUSAL THAT SAYS NOTHING RAN, for the reason
// handleWorkerForwardRequest states -- and here the reading is unambiguous:
// there is no handler, so nothing was reached.
func (s *nodeService) handleModelForwardRequest(peerId string, req *nodev1.ModelForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("model forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_ModelForwardResponse{
				ModelForwardResponse: &nodev1.ModelForwardResponse{
					RequestId:          req.GetRequestId(),
					ErrorCode:          "not_configured",
					ErrorMessage:       "no worker forward handler on this node",
					RefusedBeforeStart: true,
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE, for handleWorkerForwardRequest's reason: a
	// generation runs for as long as the model takes, and inline it held this
	// peer's receive loop -- and the ModelForwardCancel that would end it --
	// for the duration.
	s.serveForward(stream.Context(), forwardFamilyModel, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedModelCall(ctx, req, stream.Send)
	})
}

// handleModelForwardCancel stops an in-flight forwarded model call.
func (s *nodeService) handleModelForwardCancel(peerId string, cancel *nodev1.ModelForwardCancel) {
	if s.workerForwardHandler == nil {
		return
	}
	s.logger.Debug("model forward cancel", "peer_id", peerId, "request_id", cancel.GetRequestId())
	s.forwards.cancel(forwardFamilyModel, peerId, cancel.GetRequestId())
	s.workerForwardHandler.CancelForwardedModelCall(context.Background(), cancel.GetRequestId())
}

// handleModelPullForwardRequest dispatches an inbound model pull to this
// replica's local handler (epic memql#5103).
func (s *nodeService) handleModelPullForwardRequest(peerId string, req *nodev1.ModelPullForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("model pull forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_ModelPullForwardResponse{
				ModelPullForwardResponse: &nodev1.ModelPullForwardResponse{
					RequestId:    req.GetRequestId(),
					Model:        req.GetModel(),
					ErrorCode:    "not_configured",
					ErrorMessage: "no worker forward handler on this node",
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE, and for a pull this is not optional. The handler
	// does not return until the download ends -- up to ModelPullTimeoutDefault,
	// four hours -- and this function runs on the peer stream's RECEIVE loop.
	// Called inline, one pull would stop this node reading heartbeats, event
	// forwards, and every other forward from that peer for the duration, until
	// the liveness checker marked a healthy peer offline.
	//
	// It would also make the cancel unreachable: ModelPullForwardCancel arrives
	// on the SAME stream, so the only message that could end the block is the
	// one the block prevents us reading.
	//
	// This is the invariant handleAiForwardRequest states for itself ("The AI
	// handlers spawn their own worker goroutines for long-running work, so this
	// does not block the receive path"); a pull is the longest-running thing on
	// this surface and needs it most.
	//
	// The pull keeps the base context it always had -- one the stream ending
	// does not cancel -- and the registration adds its cancel on top, so the
	// ModelPullForwardCancel ends it whichever goroutine reads it first.
	s.serveForward(context.WithoutCancel(stream.Context()), forwardFamilyModelPull, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedModelPull(ctx, req, stream.Send)
	})
}

// handleModelPullForwardCancel stops an in-flight forwarded pull.
func (s *nodeService) handleModelPullForwardCancel(peerId string, cancel *nodev1.ModelPullForwardCancel) {
	if s.workerForwardHandler == nil {
		return
	}
	s.logger.Debug("model pull forward cancel", "peer_id", peerId, "request_id", cancel.GetRequestId())
	s.forwards.cancel(forwardFamilyModelPull, peerId, cancel.GetRequestId())
	s.workerForwardHandler.CancelForwardedModelPull(context.Background(), cancel.GetRequestId())
}

// handleModelProbeForwardRequest dispatches an inbound model probe to this
// replica's local handler (epic memql#5146).
func (s *nodeService) handleModelProbeForwardRequest(peerId string, req *nodev1.ModelProbeForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("model probe forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_ModelProbeForwardResponse{
				ModelProbeForwardResponse: &nodev1.ModelProbeForwardResponse{
					RequestId:    req.GetRequestId(),
					Model:        req.GetModel(),
					ErrorCode:    "not_configured",
					ErrorMessage: "no worker forward handler on this node",
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE, for handleModelPullForwardRequest's reason and with
	// the same two consequences. The handler does not return until the suite
	// ends -- up to DefaultModelProbeTimeout -- and this function runs on the
	// peer stream's RECEIVE loop, so calling it inline would stop this node
	// reading heartbeats and every other forward from that peer for the
	// duration. It would also make the cancel unreachable, since
	// ModelProbeForwardCancel arrives on the SAME stream.
	s.serveForward(context.WithoutCancel(stream.Context()), forwardFamilyModelProbe, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedModelProbe(ctx, req, stream.Send)
	})
}

// handleModelProbeForwardCancel stops an in-flight forwarded probe.
func (s *nodeService) handleModelProbeForwardCancel(peerId string, cancel *nodev1.ModelProbeForwardCancel) {
	if s.workerForwardHandler == nil {
		return
	}
	s.logger.Debug("model probe forward cancel", "peer_id", peerId, "request_id", cancel.GetRequestId())
	s.forwards.cancel(forwardFamilyModelProbe, peerId, cancel.GetRequestId())
	s.workerForwardHandler.CancelForwardedModelProbe(context.Background(), cancel.GetRequestId())
}

// handleAppCallForwardRequest dispatches an inbound app-door call to this
// replica's local handler (the planner/app-source design, section 3a).
//
// The no-handler answer is a REFUSAL THAT SAYS NOTHING RAN, for the reason
// handleWorkerForwardRequest states: there is no handler, so no session was
// opened, and the sender's chain may move on to its next source.
func (s *nodeService) handleAppCallForwardRequest(peerId string, req *nodev1.AppCallForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("app call forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_AppCallForwardResponse{
				AppCallForwardResponse: &nodev1.AppCallForwardResponse{
					RequestId:          req.GetRequestId(),
					ErrorCode:          "not_configured",
					ErrorMessage:       "no worker forward handler on this node",
					RefusedBeforeStart: true,
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE, and an app session is the case that needs it
	// most after a pull: it runs for minutes, and inline it would stop this
	// node reading heartbeats, events and every other forward from the peer
	// -- including the AppCallForwardCancel that would end it.
	s.serveForward(stream.Context(), forwardFamilyApp, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedAppCall(ctx, req, stream.Send)
	})
}

// handleAppSignInForwardRequest dispatches one sign-in action to this replica's
// local handler.
func (s *nodeService) handleAppSignInForwardRequest(peerId string, req *nodev1.AppSignInForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.workerForwardHandler == nil {
		s.logger.Warn("app sign-in forward request received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_AppSignInForwardResponse{
				AppSignInForwardResponse: &nodev1.AppSignInForwardResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    "not_configured",
					ErrorMessage: "no worker forward handler on this node",
				},
			},
		})
		return
	}
	// ON ITS OWN GOROUTINE, as every forward is: this runs on the peer's receive
	// loop, and the handler reads the store.
	s.serveForward(stream.Context(), forwardFamilyAppSignIn, peerId, req.GetRequestId(), func(ctx context.Context) {
		s.workerForwardHandler.HandleForwardedAppSignIn(ctx, req, stream.Send)
	})
}

// handleAppCallForwardCancel stops an in-flight forwarded app call.
func (s *nodeService) handleAppCallForwardCancel(peerId string, cancel *nodev1.AppCallForwardCancel) {
	if s.workerForwardHandler == nil {
		return
	}
	s.logger.Debug("app call forward cancel", "peer_id", peerId, "request_id", cancel.GetRequestId())
	s.forwards.cancel(forwardFamilyApp, peerId, cancel.GetRequestId())
	s.workerForwardHandler.CancelForwardedAppCall(context.Background(), cancel.GetRequestId())
}

// SetWorkerForwardHandler installs the agent-side handler for inbound worker
// dispatches. Left nil on every non-agent binary.
func (s *nodeService) SetWorkerForwardHandler(h WorkerForwardHandler) {
	s.workerForwardHandler = h
}

// SetWorkerForwardResponseSink installs the agent-side sink for replies to
// worker dispatches this node forwarded.
func (s *nodeService) SetWorkerForwardResponseSink(sink WorkerForwardResponseSink) {
	s.workerForwardResponse = sink
}

// handleDeployControlForwardRequest dispatches an inbound deploy-control
// envelope to the identity node's local handler (memql#3380). Single request
// -> single response.
//
// A node with no handler answers with a transport error rather than dropping
// the message: the originating handler is parked on this reply, and a dropped
// message would turn "this node cannot serve deploy control" into a hang. The
// message deliberately reads the same way the local no-service path reads, so
// an operator sees one explanation whichever node the portal happened to hit.
func (s *nodeService) handleDeployControlForwardRequest(peerId string, req *nodev1.DeployControlForwardRequest, stream nodev1.NodeService_StreamServer) {
	if s.deployControlForwardHandler == nil {
		s.logger.Warn("deploy control forward received but no handler configured",
			"peer_id", peerId, "request_id", req.GetRequestId(),
		)
		_ = stream.Send(&nodev1.NodeServerMessage{
			MessageId:   id.NewShortId(),
			CorrelateTo: req.GetRequestId(),
			Payload: &nodev1.NodeServerMessage_DeployControlForwardResponse{
				DeployControlForwardResponse: &nodev1.DeployControlForwardResponse{
					RequestId:    req.GetRequestId(),
					ErrorCode:    "not_configured",
					ErrorMessage: "deploy console: this node has no deploy-control service (it runs on the identity node)",
				},
			},
		})
		return
	}
	s.deployControlForwardHandler.HandleForwardedRequest(stream.Context(), req, stream.Send)
}

// handleWorkbenchForwardCancel forwards a cancel notification to the
// workbench-side handler so it can stop in-flight work for the
// request_id (kill exec, abort http_fetch).
func (s *nodeService) handleWorkbenchForwardCancel(peerId string, cancel *nodev1.WorkbenchForwardCancel) {
	if cancel == nil || s.workbenchForwardHandler == nil {
		return
	}
	s.workbenchForwardHandler.CancelForwardedRequest(context.Background(), cancel.GetRequestId())
}

// buildHeartbeatMessage constructs a NodeHeartbeat envelope for the given
// health status, stamped with the current time. Used by the connection's
// heartbeat loop to enqueue heartbeats on the existing send channel.
func buildHeartbeatMessage(health nodev1.NodeHealthStatus) *nodev1.NodeClientMessage {
	return &nodev1.NodeClientMessage{
		MessageId: id.NewShortId(),
		Payload: &nodev1.NodeClientMessage_Heartbeat{
			Heartbeat: &nodev1.NodeHeartbeat{
				Ts:     timestamppb.New(time.Now()),
				Health: health,
			},
		},
	}
}
