package app

import (
	"context"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/events"
	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/node"
	"github.com/znasllc-io/memql/component/server"
)

// nodeTokenRevocationResolver bridges the node package's
// NodeTokenRevocationResolver port to a live *identity.Store. Lives
// in the app/ layer so the node package stays free of any identity-
// store dependency -- node sits below identity in the dependency
// graph; this bridge connects them at wire time.
//
// "Not found" is treated as not-revoked: an operator-CLI-minted token
// from before memql#347's persistence shipped has no row to look up,
// but its JWT signature is still valid. Only an explicit row state
// (Active == false from a /admin/tokens revoke) stops it. memql#349.
type nodeTokenRevocationResolver struct {
	Store *identity.Store
}

// IsNodeTokenRevoked implements node.NodeTokenRevocationResolver.
// Looks up the v1:identity:identity[node_token] row by
// (nodeType, nodeId) via the store API memql#347 shipped. Returns
// true when the row exists AND Active == false (operator-revoked).
// Lookup failures surface as errors so the interceptor logs +
// rejects rather than silently admitting traffic on a partial check.
func (r *nodeTokenRevocationResolver) IsNodeTokenRevoked(ctx context.Context, nodeType, nodeId string) (bool, error) {
	if r == nil || r.Store == nil {
		return false, nil
	}
	row, err := r.Store.LookupNodeTokenIdentityByBinding(ctx, identity.NodeTokenBinding{
		NodeType: nodeType,
		NodeId:   nodeId,
	})
	if err != nil {
		return false, err
	}
	if row == nil {
		// No persisted row -- operator-CLI mint that pre-dates #347
		// persistence, or single-node dev. Treat as not-revoked; the
		// JWT signature is still the authority.
		return false, nil
	}
	return !row.Active, nil
}

// cluster wires distributed node components via bootstrap strategy and emits
// the system.startup event with infrastructure metadata for automations.
func (a *App) cluster() {
	// Integration-executor audit (memql#3614 item 6). Runs HERE because this
	// is the last phase every Build() calls, and it is the first point at
	// which every integration has registered -- the integrations phase is not
	// enough (setupWorkerService registers integration.agentworker from the
	// TRANSPORT phase). Anything earlier would report registered integrations
	// as missing.
	//
	// Fatal on the decidable half only: a builtin naming a capability its
	// PRESENT integration does not offer is a typo in every build. The
	// build-tag-absent half is a warning the engine emits itself; see
	// component/memql/integration_executor_audit.go for why the split is where
	// it is.
	if a.engine != nil {
		if err := a.engine.AuditIntegrationExecutors(); err != nil {
			a.fatal("integration executor audit refused boot", "error", err)
		}
	}

	nodeIdentity := node.NewIdentity(a.Version)

	// Automation invoke path (memql#3310). Wired here because this is where
	// the node's own (type, id) is resolved, and the relay stamps both onto
	// every trace frame -- the UI has to name the cluster and node a run
	// executed against, and the cluster-e2e assertion for the cross-node hop
	// is literally "the executing node differs from the requesting one".
	a.wireAutomationRunner(string(nodeIdentity.Type), nodeIdentity.ID)

	// Self-bootstrap a node-class JWT when MEMQL_NODE_TOKEN is empty
	// but the operator opted into self-bootstrap via
	// MEMQL_NODE_BOOTSTRAP_TOKEN + MEMQL_IDENTITY_VERIFIER_BASE_URL (see
	// memql#338 and component/node/bootstrap_token.go). No-op when
	// MEMQL_NODE_TOKEN was provisioned out-of-band; logs + proceeds
	// on bootstrap failure rather than blocking cluster startup
	// (the empty-token path is the legacy fallback every dev / unit-
	// test setup has been running under for months).
	if err := nodeIdentity.EnsureBearerToken(context.Background(), a.Logger); err != nil {
		if a.Logger != nil {
			a.Logger.Warn("node bootstrap failed; proceeding with empty BearerToken (every NodeService.Stream call will fail with 'authorization header missing' until MEMQL_NODE_TOKEN is set out-of-band or the bootstrap path is fixed)",
				"error", err.Error(),
				"node_type", nodeIdentity.Type,
				"node_id", nodeIdentity.ID,
			)
		}
	}

	// DB-based peer discovery: query v1:cluster:node for an existing
	// healthy peer to connect to. If found, set identity.ParentAddress
	// so ParentConnector will dial that peer. First node in a fresh
	// cluster finds nothing and becomes the mesh root.
	bootCtx := node.BootstrapContext{
		Identity: nodeIdentity,
		Logger:   a.Logger,
		EventBus: a.eventBus,
		Engine:   a.engine,
		Version:  a.Version,
		Wiring:   a.wiring,
	}
	// Only real mesh node types participate in the peer mesh. A node
	// running an explicit non-mesh MEMQL_NODE_TYPE (e.g. the identity
	// auth service, which has no node token) must NOT discover + dial a
	// parent: the ParentConnector would dial it tokenless and spam
	// "node auth: token extraction failed" on the target every retry.
	if node.ValidNodeTypes[nodeIdentity.Type] {
		node.DiscoverPeerAddress(bootCtx)
	}

	bootstrap := node.BootstrapFor(nodeIdentity.Type)
	nodeDeps, err := bootstrap.NodeDependencies(bootCtx)
	if err != nil {
		a.fatal("failed to create node dependencies", "error", err)
	}
	a.Dependencies = append(a.Dependencies, nodeDeps...)

	// Wire AI/voice forwarding across the cluster:
	//   * On BFF binaries: install the outbound AiForwardRouter on the
	//     gRPC server (so AI handlers proxy to workers), the
	//     WorkerDialer to open one outbound NodeService stream per
	//     worker type (seeded by MEMQL_WORKER_PEERS, then reconciled
	//     against v1:cluster:node via event + 30s ticker), and the
	//     response sinks on every inbound channel the BFF might receive
	//     AiForwardResponse over (NodeServer, ParentConnector, the
	//     dialer's own streams).
	//   * On worker binaries: install the AiForwardHandler shim on
	//     NodeServer so each inbound AiForwardRequest dispatches into
	//     the local grpcServer's AI handlers as if the client had
	//     connected directly.
	var peerMgr *node.PeerManager
	var nodeServer *node.NodeServer
	var parentConnector *node.ParentConnector
	var eventBridge *node.EventBridge
	for _, dep := range nodeDeps {
		switch d := dep.(type) {
		case *node.PeerManager:
			peerMgr = d
		case *node.NodeServer:
			nodeServer = d
		case *node.ParentConnector:
			parentConnector = d
		case *node.EventBridge:
			eventBridge = d
		}
	}

	// The durable DeliverySubstrate (memql#1263) is the cross-replica
	// GUARANTEE for keyed traffic that must survive a replica switch. Phase 1 of
	// epic memql#1259 (memql#1264) put the chat-reply path on it; that path went
	// with the conversational product, and what rides it now is streamed
	// responses (memql#1266) and the run lifecycle (below). Ordinary bus events
	// stay on the mesh broadcast, which since memql#5338 reaches every
	// participant over every stream, in both directions.
	//
	// memql#1289 wires the EventBridge as the substrate's mesh FAST-PATH (the
	// low-latency half deferred from #1264): on a durable Publish the substrate
	// also broadcasts a best-effort hint over the mesh, and the owning replica's
	// inbound handler feeds it to HandleFastPath so a cross-node subscriber wakes
	// INSTANTLY instead of falling back to the 250ms durable-poll floor. The
	// durable outbox remains the delivery GUARANTEE -- the hint only short-
	// circuits latency, never advances a cursor, and dedups by EventID against
	// the durable pull so the two paths collapse to exactly one delivery (ADR
	// 4.5). This is the prerequisite for the #1266 streaming cutover. RPC
	// dispatch = #1265, retirement of the old machinery = #1267 -- out of scope.
	if node.ValidNodeTypes[nodeIdentity.Type] && a.eventBus != nil {
		dbGetter := func() *bun.DB {
			if a.db == nil {
				return nil
			}
			return a.db.BunDB()
		}
		// Build the durable delivery substrate ONCE and stash it on the App so
		// every migrated path shares it: chat-reply (memql#1264) here, and the
		// client-tool RPC return leg (memql#1265) in the forwarder-wiring block
		// below.
		//
		// memql#1289 constructs it WITH the EventBridge fast-path when the mesh is
		// up: on a durable Publish the substrate also broadcasts a best-effort hint
		// so a cross-node subscriber wakes instantly instead of at the 250ms
		// durable-poll floor. The sink (HandleFastPath) is wired symmetrically so
		// this node also consumes inbound hints for the spaces it owns. When
		// EventBridge is absent (single-node / non-mesh binary) the substrate runs
		// durable-only -- a supported mode (ADR 4.5 rule 3).
		var substrate *node.Substrate
		if eventBridge != nil {
			substrate = node.NewSubstrateWithMeshFastPath(dbGetter, eventBridge, a.Logger)
			eventBridge.SetFastPathSink(substrate.HandleFastPath)
		} else {
			substrate = node.NewSubstrateWithStore(dbGetter, a.Logger)
		}
		a.deliverySubstrate = substrate
		// Streaming over the substrate (memql#1266): hand the substrate to the
		// gRPC server so the token-streaming + audio-streaming handlers produce
		// (worker) / consume (WS-owning bff) ordered chunks over it, surviving a
		// mid-stream replica switch. Set on every mesh node; the handlers pick the
		// producer vs consumer role from the node type at call time.
		if a.grpcServer != nil {
			a.grpcServer.SetDeliverySubstrate(substrate, nodeIdentity.ID)
		}
		// Retention sweep for the substrate's tables (memql#1328): mesh_outbox
		// rows older than the MEMQL_MESH_OUTBOX_RETENTION watermark (default
		// 24h; 0/negative disables) and mesh_cursor rows stale past the same
		// watermark are deleted on an hourly per-node ticker, mirroring the
		// automation_execution_claims pruning precedent (memql#561). Deletes
		// are idempotent, so every replica sweeping concurrently is harmless --
		// the same multi-node posture as the #561 prune. mesh_key_seq is
		// deliberately not swept (see pgOutboxStore.SweepOlderThan).
		a.Dependencies = append(a.Dependencies, node.NewOutboxRetention(dbGetter, a.Logger))

		// Run-lifecycle path on the durable substrate (memql#1495, ported from
		// the plan lifecycle in memql#5053): run graph events
		// (graph.node.created/updated.v1:work:run) get a real at-least-once
		// delivery leg. Before the port they rode the EventBridge mesh
		// broadcast ONLY -- and a broadcast dropped while a consumer was
		// routeless (the #1388 peer-decay incident) is exactly what leaves a
		// compiled run unexecuted, which the abandoned sweep then closes with
		// a message about a node going away.
		//   - Producer side (every mesh node): on a locally-produced run graph
		//     event, RunDelivery durably Publishes a Deliverable keyed by the
		//     fixed run:lifecycle key. A run row is written by the node that
		//     opened it and by the node executing it, so both produce.
		//   - Consumer side (the replicas that EXECUTE runs): Subscribe once
		//     and fan the durable stream back onto the local bus, where the
		//     run dispatcher's subscription consumes it -- catching up on
		//     cursor-pull replay after a route gap.
		// The mesh broadcast is left fully intact as the latency fast-path and
		// the inbound copy is NOT suppressed (unlike chat-reply), because the
		// dispatcher CLAIMS a run before executing it: a duplicate (mesh +
		// replay) collapses at that claim, so this can only ever ADD a missed
		// delivery, never double-execute.
		//
		// Consumers are the AGENT (step execution) AND the PLANNER (compile).
		// Design-record section H splits those two; both listen to the same
		// run graph events. Without the planner on this durable leg, a compile
		// handoff opened on the bff that lost its mesh fast-path would sit in
		// `compiling` until the abandoned sweep closed it.
		consumesRunLifecycle := nodeIdentity.Type == node.NodeTypeAgent ||
			nodeIdentity.Type == node.NodeTypePlanner
		if rd := node.NewRunDelivery(nodeIdentity, substrate, a.eventBus, consumesRunLifecycle, a.Logger); rd != nil {
			a.Dependencies = append(a.Dependencies, rd)
			a.Logger.Info("run-lifecycle path routed through durable delivery substrate",
				"node_id", nodeIdentity.ID, "node_type", string(nodeIdentity.Type),
				"consumes_run_lifecycle", consumesRunLifecycle)
		}
		// BFF (and any mesh node that accepts createGoal without a local
		// Compiler) hands compile to the cluster through the run graph event.
		// Enable that forward here, once the durable path exists: without it
		// createGoal refuses with "no compile surface" rather than accepting
		// a run nobody will compile.
		if work := a.lookupWorkIntegration(); work != nil {
			work.EnableCompileViaEvent()
			if a.clusterGuard != nil {
				work.SetRunClaimer(a.clusterGuard.StrictClaimer())
			}
			work.SetAppRecoveryPublisher(a.eventBus.Publish)
		}
	} else if a.eventBus != nil && a.clusterGuard != nil {
		// A non-mesh node (identity) can still lead cron and run the work
		// sweep, which needs the claimer, the recovery publisher and a
		// durable way to offer a stale Apps run to the agents. Producer only:
		// this node executes nothing. Why, and what is deliberately left
		// out: work_recovery_off_mesh.go.
		if work := a.lookupWorkIntegration(); work != nil {
			substrate := node.NewSubstrateWithStore(func() *bun.DB {
				if a.db == nil {
					return nil
				}
				return a.db.BunDB()
			}, a.Logger)
			if rd := wireWorkRecoveryOffMesh(work, a.clusterGuard.StrictClaimer(), a.eventBus, nodeIdentity, substrate, a.Logger); rd != nil {
				a.Dependencies = append(a.Dependencies, rd)
			}
		}
	}

	// Install the class="node" JWT enforcement interceptor on
	// NodeService.Stream (#105) + the memql#349 revocation gate that
	// rides alongside. When the verifier isn't wired (single-node dev
	// / binaries with no identity) the interceptor is a no-op pass-
	// through; otherwise NodeService.Stream rejects every non-node-
	// class bearer AND every NodeService.Stream open from a node
	// whose v1:identity:identity[node_token] row is Active == false
	// (operator has revoked via /admin/tokens). The revocation check
	// short-circuits to a 5s in-process cache so a healthy peer
	// pinging every ~30s costs at most one DB read per cache window.
	if nodeServer != nil && a.identityVerifier != nil {
		var revCheck *node.NodeRevocationCheck
		if a.engine != nil {
			revCheck = &node.NodeRevocationCheck{
				Resolver: &nodeTokenRevocationResolver{
					Store: &identity.Store{Engine: a.engine, Logger: a.Logger},
				},
			}
		}
		nodeServer.SetAuthInterceptor(node.NodeClassStreamInterceptorWithRevocation(a.identityVerifier, revCheck, a.Logger))
	}

	// Wire the authored-runtime cluster owner gate (epic memql#954, #961 / #959):
	// distribute owners across the live mesh so an owner's SCHEDULED authored
	// automations fire on exactly one node cluster-wide rather than once per
	// replica whose cron ticked. Event triggers do not consult it: they fire on
	// the node where their event happened, claimed once across replicas
	// (memql#6022, F2). The membership view is self + the live peer set, read
	// live so a membership change rebalances without a restart. Single-node
	// (peerMgr nil or empty mesh) keeps the default where this node owns every
	// owner.
	if a.authoredScheduler != nil && peerMgr != nil {
		ownerGate := automations.NewAuthoredOwnerGate(nodeIdentity.ID, func() []string {
			ids := []string{nodeIdentity.ID}
			for _, p := range peerMgr.AllPeers() {
				if p != nil && p.Info != nil && p.Info.NodeId != "" {
					ids = append(ids, p.Info.NodeId)
				}
			}
			return ids
		})
		a.authoredScheduler.SetOwnerGate(ownerGate.OwnsOwner)
		a.Logger.Info("authored runtime cluster owner gate wired", "self_node", nodeIdentity.ID)
	}

	if peerMgr != nil {
		if nodeIdentity.Type == node.NodeTypeBFF {
			// BFF-side forwarding: create the router, plug it into the
			// gRPC AI handlers, and point the parent connector at it
			// so it can dispatch inbound AiForwardResponse messages.
			forwarder := memqlgrpc.NewAiForwardRouter(peerMgr, a.Logger)
			if a.grpcServer != nil {
				a.grpcServer.SetAiForwarder(forwarder)
			}
			if nodeServer != nil {
				nodeServer.SetAiForwardResponseSink(forwarder)
			}
			if parentConnector != nil {
				parentConnector.SetAiForwardResponseSink(forwarder)
			}

			// Deploy-control forwarding, bff -> identity (memql#3380). The
			// portal is served ONLY by the bff and a SPA dials the origin that
			// served it, while DeployControlService shells out against an
			// on-disk overlay checkout and therefore exists only on the
			// identity node. Without this route the portal's Deployments page
			// renders populated -- history is ordinary concept rows -- and
			// answers UNIMPLEMENTED to live state and to every control.
			//
			// The sinks go on every inbound channel a reply can arrive over:
			// the WorkerDialer's own stream (the normal case, since the bff
			// dials identity) and the parent connection (peer discovery can
			// make identity this node's parent). The caller's authority rides
			// the forward explicitly and is re-verified on the receiving side;
			// see component/grpc/deploy_control_forward.go.
			deployForwarder := memqlgrpc.NewDeployControlForwardRouter(peerMgr, a.Logger)
			if a.grpcServer != nil {
				a.grpcServer.SetDeployControlForwarder(deployForwarder)
			}
			if parentConnector != nil {
				parentConnector.SetDeployControlForwardResponseSink(deployForwarder)
			}

			// Install the WorkerDialer so the BFF opens outbound
			// NodeService streams to each worker. Without this the
			// forwarder has no *peerConnection to Send on -- accepting
			// inbound streams (workers dialing us) would only give us
			// a server-side send handle, and NodeClientMessage is a
			// client->server message. Seeds from MEMQL_WORKER_PEERS
			// cover first-boot before v1:cluster:node is populated;
			// DB discovery (via engine query + event subscription)
			// takes over once the cluster has registered its nodes.
			seeds := a.workerPeerSeedsFromEnv()
			if dialer := node.NewWorkerDialer(
				nodeIdentity,
				peerMgr,
				a.engine,
				a.eventBus,
				seeds,
				a.Logger,
			); dialer != nil {
				dialer.SetAiForwardResponseSink(forwarder)
				dialer.SetDeployControlForwardResponseSink(deployForwarder)
				a.Dependencies = append(a.Dependencies, dialer)
			}
		} else {
			// Worker-side: install the shim handler on NodeServer so
			// inbound AiForwardRequest messages route into the local
			// gRPC AI handlers.
			if nodeServer != nil && a.grpcServer != nil {
				nodeServer.SetAiForwardHandler(a.grpcServer.AiForwardHandler())
			}

			// Cognition + Planner both originate AgentGenerateTurnMsg
			// forwards to agent peers (cognition for chat-driven
			// turns, planner for Plan-execution dispatch). Each gets
			// its own AiForwardRouter + WorkerDialer narrowed to
			// agent peers. The router is also exposed to the
			// integration of the same name so it can Forward() from
			// its handlers.
			if nodeIdentity.Type == node.NodeTypePlanner {
				forwarder := memqlgrpc.NewAiForwardRouter(peerMgr, a.Logger)
				a.agentForwarder = forwarder
				if nodeServer != nil {
					nodeServer.SetAiForwardResponseSink(forwarder)
				}
				if parentConnector != nil {
					parentConnector.SetAiForwardResponseSink(forwarder)
				}

				seeds := a.workerPeerSeedsFromEnv()
				if dialer := node.NewWorkerDialer(
					nodeIdentity,
					peerMgr,
					a.engine,
					a.eventBus,
					seeds,
					a.Logger,
				); dialer != nil {
					dialer.SetDialTypes(node.NodeTypeAgent)
					dialer.SetAiForwardResponseSink(forwarder)
					a.Dependencies = append(a.Dependencies, dialer)
				}

				// Inject the freshly-created forwarder onto the
				// integration of this node-type. Done here (not in
				// the integration phase) because the forwarder
				// doesn't exist until the cluster phase has the
				// PeerManager + node topology resolved. Each helper
				// is build-tagged for its node type and reads back
				// the integration via type assertion.
				if nodeIdentity.Type == node.NodeTypePlanner {
					a.attachAgentForwarderToPlanner(forwarder)
				}
			}

			// Workbench forwarding (cluster-mode optional) is wired below, after
			// this split, for every node type at once. What it does per type:
			//
			//   * On bff and agent binaries when MEMQL_WORKBENCH_REMOTE is set:
			//     create a workbench.ForwardRouter, install it as the
			//     response sink on every inbound channel, install the
			//     dialer narrowed to NodeTypeWorkbench peers, and wire
			//     the router into the local workbench integration so its
			//     dispatch handler delegates to it.
			//
			//   * On workbench binaries: install the workbench-side
			//     ForwardHandler on NodeServer so inbound
			//     WorkbenchForwardRequest envelopes dispatch into the
			//     local Integration's exec/fs/http handlers.
			//
			// All wiring is best-effort as far as the BOOT path goes -- a
			// missing integration / engine / nodeServer logs and continues
			// rather than failing startup. The default (single-node) mode
			// keeps working because the integration dispatches locally when
			// no remote mode was requested.
			//
			// What is NOT best-effort any more is the dispatch (memql#3506):
			// with MEMQL_WORKBENCH_REMOTE set, a workbench call that cannot
			// reach a workbench peer is REFUSED rather than run here. The
			// wiring failures above therefore log at ERROR -- the node boots,
			// but its workbench surface will refuse everything until the
			// wiring is fixed.
		}

		// The BFF also embeds memory; install its authenticated fleet transport
		// after the shared dialer exists, outside the worker-only branch.
		a.wireWorkerForwarding(nodeIdentity, peerMgr, nodeServer, parentConnector)

		// Workbench forwarding is wired OUTSIDE the bff/worker split, on purpose.
		// wireWorkbenchForwarding has carried a NodeTypeBFF case since epic
		// memql#4900 -- the bff serves packageDeploy, which builds, and a build
		// forwards to a workbench peer -- but the call lived inside the worker
		// else branch above, so on the bff it never ran. The bff then had a
		// workbench integration with no router, and with MEMQL_WORKBENCH_REMOTE
		// set every package build refused with "no healthy workbench peer is
		// reachable" while two workbench pods sat healthy in its own peer table.
		// The function switches on the node type itself, and every type it does
		// not name is a no-op, so one call here is right for all of them. It
		// comes AFTER the bff branch so existingWorkerDialer finds the dialer
		// that branch installed and the bff keeps one dialer, not two.
		// TestTheClusterPhaseWiresWorkbenchForwardingOnTheBff pins the placement.
		a.wireWorkbenchForwarding(nodeIdentity, peerMgr, nodeServer, parentConnector)
	}

	// The installer uses that exact authenticated router and the Library client
	// retained during transport. Constructing it in transport silently left every
	// receiver unconfigured because the router did not exist yet. A missing route
	// still refuses configuration; there is no local-execution fallback.
	a.wireInstallationSelection()

	// The pipelines executor (epic memql#5478), on agent nodes: AFTER the
	// workbench router above, which it forwards cluster steps over, and
	// outside the mesh block, so an agent with no mesh still registers one
	// that names what it lacks. A no-op on every other node type.
	a.wirePipelinesExecutor(nodeIdentity)

	// Deploy-control receiving side (memql#3380). Installed on whichever node
	// actually HAS a DeployControlService -- in practice the identity node,
	// because the service shells out against an on-disk overlay checkout.
	//
	// Wired here rather than in setupDeployControlService because the NodeServer
	// does not exist yet at that point in the identity build (it is created by
	// this phase). The type assertion is how app/ reaches the service without a
	// build tag: a.deployControlService is `any`, populated only by the
	// identity-tagged bootstrap, so this is a no-op on every other binary.
	if nodeServer != nil && a.deployControlService != nil {
		if svc, ok := a.deployControlService.(memqlv1.DeployControlServiceServer); ok {
			if h := memqlgrpc.NewDeployControlForwardHandler(svc, a.Logger); h != nil {
				nodeServer.SetDeployControlForwardHandler(h)
				a.Logger.Info("deploy-control forward handler installed on NodeService.Stream "+
					"(the portal is served by the bff; deploy control lives here)",
					"node_id", nodeIdentity.ID, "node_type", string(nodeIdentity.Type))
			}
		}
	}

	// Store node identity for startup event emission.
	a.nodeIdentity = nodeIdentity

	// Capture this node's lifecycle state machine (Starting/Ready/Draining/
	// Stopped, memql#1268) and bridge it to the readiness surface: the moment
	// the node enters Draining (or the terminal Stopped) the readiness probe
	// (/healthz, /readyz) must flip to 503 so k8s/LB de-route it -- while
	// /livez stays 200 (readiness != liveness). The observer fires only on an
	// actual transition. The advertised gossip health rides the heartbeats
	// (peerConnection healthFn / server heartbeat), so peers route around a
	// Draining node at once rather than after a missed-heartbeat timeout.
	// node sits below component/server in the import graph, so the bridge is
	// wired here in app/ (same pattern as BeginDrain -> server.SetDraining).
	if peerMgr != nil {
		a.nodeLifecycle = peerMgr.Lifecycle()
		selfStatus := a.wireNodeSelfStatus(nodeIdentity, a.nodeLifecycle)
		// What this node hears, on its own row (memql#5338, D7): the report
		// Cluster > Mesh draws, refreshed by the heartbeat above.
		if selfStatus != nil && eventBridge != nil {
			selfStatus.SetMeshReporter(eventBridge.MeshReport)
		}
		a.nodeLifecycle.SetObserver(func(_, newState node.LifecycleState) {
			if newState == node.LifecycleDraining || newState == node.LifecycleStopped {
				server.SetDraining(true)
			}
			a.Logger.Info("node lifecycle transition",
				"node_id", nodeIdentity.ID,
				"state", newState.String(),
			)
			selfStatus.SyncLifecycle()
		})

		// Operator maintenance trigger (memql#1270): bring up the
		// operator-drain channel app.Run's wait path selects on, and wire
		// the owner/admin-gated gRPC NodeMaintenanceMsg handler to it via
		// the grpcServer. The handler resolves the caller's AccessContext,
		// rejects non-owner/admin, and calls RequestOperatorDrain on a
		// drain request -- funneling into the SAME #1269 drain sequence
		// SIGTERM uses. Only on mesh binaries with a lifecycle; non-mesh
		// builds have no maintenance entrypoint (the handler reports
		// unavailable). A node's NodeMaintenanceMsg targets the node that
		// receives it: operators address a specific node directly (its
		// gRPC address / a port-forward), matching how the ordered-rollout
		// driver drives one replica at a time.
		a.opDrain = make(chan struct{})
		if a.grpcServer != nil {
			a.grpcServer.SetNodeMaintenanceHandler(&appNodeMaintenanceHandler{app: a})
		}

		// Active topology reconciliation / fast reaper (epic memql#1871,
		// memql#1874). BFF replicas start the loop; a Postgres advisory
		// lock elects ONE cluster-wide leader that reconciles, so two replicas
		// never double-retire the same node. Only BFF owns the unrestricted
		// worker fan-out; identity and worker peer graphs cannot establish
		// cluster-wide absence. It drives topology freshness to
		// seconds by retiring (a) nodes whose deployment is superseded/failed/
		// rolled_back (supersededDeployments, immediate) and (b) nodes
		// directly discoverable roles absent from the live mesh past grace --
		// the crash/OOM/forced-replace case the gossip status writer misses and
		// the 30-min prune (pruneStaleClusterNodes) only mops up lazily.
		// The prune stays as the backstop; both write the same idempotent
		// terminal health="stopped", so they never conflict. Wired here in app/
		// because the reconciler needs the PeerManager (mesh view), the engine
		// (queries + the retire mutation), and the cluster DB (the advisory
		// lock) all resolved -- exactly the cluster-phase neighborhood the
		// WorkerDialer is wired in.
		if a.engine != nil {
			// memql#1930: the reconciler's leader-election advisory lock is
			// session-scoped and held for the loop's LIFETIME, so it rides the
			// DIRECT (non-pooled) endpoint -- a transaction-mode pooler would
			// recycle the backend out from under the held lock. Falls back to
			// the main pool when DIRECT_DSN is unset.
			if reconciler := node.NewTopologyReconciler(
				nodeIdentity, peerMgr, a.engine, a.directDBGetter(), a.Logger,
			); reconciler != nil {
				a.Dependencies = append(a.Dependencies, reconciler)
			}
		}
	}

	// Expose node identity in /healthz so load balancers can route by type.
	server.SetNodeIdentity(
		nodeIdentity.ID,
		string(nodeIdentity.Type),
		nodeIdentity.Flavor,
		os.Getenv("MEMQL_GRPC_ADDRESS"),
	)

	a.Logger.Info("cluster node initialized",
		"node_id", nodeIdentity.ID,
		"node_type", string(nodeIdentity.Type),
		"node_address", nodeIdentity.Address,
		"parent_address", nodeIdentity.ParentAddress,
		"bootstrap", bootstrap.Description(),
	)
}

// MarkNodeReady flips this node's lifecycle from Starting to Ready
// (memql#1268), advertised on the next gossip heartbeat and consulted by the
// readiness handler. Called from the Run lifecycle once every dependency has
// reported ready, before EmitSystemStartup.
// No-op on non-mesh binaries (no PeerManager / lifecycle). Idempotent.
func (a *App) MarkNodeReady() {
	if a.nodeLifecycle == nil {
		return
	}
	if err := a.nodeLifecycle.MarkReady(); err != nil {
		// A node already past Ready (e.g. a drain raced startup) is fine --
		// don't regress it. Log and move on.
		a.Logger.Warn("node lifecycle: could not mark ready", "error", err)
		return
	}
	a.Logger.Info("node marked ready", "node_id", a.nodeIdentity.ID)
}

// BeginNodeDrain flips this node's lifecycle to Draining (memql#1268) -- the
// mechanism a graceful SIGTERM drain (memql#1269) and the operator trigger
// (memql#1270) drive. The graceful-drain BEHAVIOUR (finish in-flight work
// bounded by a grace period, then MarkNodeStopped + the dependency Stop sweep)
// is orchestrated by app.Run (memql#1269); the operator-triggered drain is
// memql#1270. Flipping to Draining advertises DRAINING in gossip (peers route
// around at once) and flips readiness to 503 (LB/k8s de-route) via the #1268
// observer, while /livez stays 200. No-op on non-mesh binaries.
func (a *App) BeginNodeDrain() {
	if a.nodeLifecycle == nil {
		return
	}
	if err := a.nodeLifecycle.MarkDraining(); err != nil {
		a.Logger.Warn("node lifecycle: could not mark draining", "error", err)
	}
}

// MarkNodeStopped flips this node's lifecycle to the terminal Stopped state
// (memql#1268), advertised as STOPPED in gossip. Called by app.Run at the END
// of the graceful SIGTERM drain (memql#1269) -- after in-flight work has
// finished (or the grace deadline fired) and immediately before the dependency
// Stop sweep tears the transport down -- so the node leaves the mesh as cleanly
// Stopped rather than vanishing mid-Draining. Stopped is terminal and a no-op
// if already there; readiness already reports 503 from the Draining transition,
// so this does not change the readiness surface. No-op on non-mesh binaries.
func (a *App) MarkNodeStopped() {
	if a.nodeLifecycle == nil {
		return
	}
	if err := a.nodeLifecycle.MarkStopped(); err != nil {
		a.Logger.Warn("node lifecycle: could not mark stopped", "error", err)
	}
}

// RequestOperatorDrain is the on-demand operator entrypoint into the
// graceful drain (memql#1270, epic memql#1259 decision #4: "a
// maintenance/Draining state triggered two ways from ONE mechanism --
// automatically on deploy (SIGTERM) and on-demand by an operator
// command"). An owner/admin operator's gRPC NodeMaintenanceMsg lands in
// the handler, which calls this. It closes the opDrain channel exactly
// once; app.Run's wait path selects on that channel alongside the OS
// shutdown signal, so the operator trigger runs the IDENTICAL drain
// sequence #1269 runs on SIGTERM -- BeginNodeDrain (Draining advertised
// in gossip + readiness 503) -> drain delay -> in-flight wait bounded by
// MEMQL_SHUTDOWN_GRACE_PERIOD -> MarkNodeStopped -> dependency Stop sweep.
// There is no separate drain code path: the operator path is a second
// TRIGGER into the one mechanism.
//
// Idempotent: a second call (or a SIGTERM that races it) is a no-op
// because the underlying drain is already under way. Returns true if THIS
// call initiated the drain, false if it was already requested. A nil
// opDrain (non-mesh binary, or a node that didn't bring the channel up)
// returns false -- such a node has no operator drain entrypoint and the
// handler reports it as unavailable rather than pretending to drain.
func (a *App) RequestOperatorDrain(reason string) bool {
	if a == nil || a.opDrain == nil {
		return false
	}
	initiated := false
	a.opDrainOnce.Do(func() {
		if reason == "" {
			reason = "operator maintenance"
		}
		a.opDrainReason.Store(reason)
		a.Logger.Warn("operator maintenance drain requested",
			"reason", reason,
			"node_id", a.operatorNodeID(),
		)
		close(a.opDrain)
		initiated = true
	})
	return initiated
}

// OperatorDrainSignal returns the channel app.Run's wait path selects on
// (closed by RequestOperatorDrain). Nil on non-mesh binaries / nodes with
// no operator entrypoint, in which case Run waits on the OS signal only.
func (a *App) OperatorDrainSignal() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.opDrain
}

// OperatorDrainReason returns the reason recorded by the operator drain
// trigger (empty if none was set). Used for shutdown log context.
func (a *App) OperatorDrainReason() string {
	if a == nil {
		return ""
	}
	if v, ok := a.opDrainReason.Load().(string); ok {
		return v
	}
	return ""
}

// operatorNodeID is a nil-safe helper for log context.
func (a *App) operatorNodeID() string {
	if a == nil || a.nodeIdentity == nil {
		return ""
	}
	return a.nodeIdentity.ID
}

// appNodeMaintenanceHandler bridges the grpc package's
// NodeMaintenanceHandler port (memql#1270) to the App so the
// owner/admin-gated NodeMaintenanceMsg handler can drive THIS node's
// lifecycle. Lives in app/ (rather than grpc/) so the grpc layer stays
// free of any App / node-lifecycle dependency -- it depends on the narrow
// port shape, the wiring layer satisfies it. The handler's auth gate
// (owner/admin) is enforced in component/grpc before this is called.
type appNodeMaintenanceHandler struct {
	app *App
}

// NodeID reports the local node's id so the operator's reply / ordered-
// rollout driver can confirm which node it actually drained.
func (h *appNodeMaintenanceHandler) NodeID() string {
	if h == nil {
		return ""
	}
	return h.app.operatorNodeID()
}

// CurrentState reports the node's current lifecycle state (lowercase:
// starting/ready/draining/stopped) so the reply echoes it.
func (h *appNodeMaintenanceHandler) CurrentState() string {
	if h == nil || h.app == nil || h.app.nodeLifecycle == nil {
		return "unknown"
	}
	return h.app.nodeLifecycle.State().String()
}

// BeginDrain runs the operator-initiated drain by funneling into the
// SAME #1269 sequence SIGTERM uses (RequestOperatorDrain). Returns
// whether THIS call initiated it (false = drain already under way, which
// the handler reports as already-draining rather than an error).
func (h *appNodeMaintenanceHandler) BeginDrain(reason string) bool {
	if h == nil || h.app == nil {
		return false
	}
	return h.app.RequestOperatorDrain(reason)
}

// EmitSystemStartup publishes the system.startup event with infrastructure metadata.
// Called from main.go after all dependencies have started. Waits briefly for the
// automation scheduler to finish registering event subscriptions.
// startupNodeID and startupNodeType answer with the SAME values
// EmitSystemStartup puts on its `node` payload, so a readiness row and the
// startup event name one node rather than two readings of the environment
// that could disagree.
func (a *App) startupNodeID() string {
	if a.nodeIdentity == nil {
		return ""
	}
	return a.nodeIdentity.ID
}

func (a *App) startupNodeType() string {
	if a.nodeIdentity == nil {
		return ""
	}
	return string(a.nodeIdentity.Type)
}

func (a *App) EmitSystemStartup() {
	if a.eventBus == nil || a.nodeIdentity == nil {
		return
	}

	// Run waits for the scheduler's Ready channel before publishing. A fixed
	// sleep cannot establish that its event subscriptions are installed.

	nodePayload := map[string]any{
		"id":      a.nodeIdentity.ID,
		"type":    string(a.nodeIdentity.Type),
		"address": a.nodeIdentity.Address,
		"version": a.Version,
		"labels":  a.nodeIdentity.Labels,
	}
	if a.nodeIdentity.Flavor != "" {
		nodePayload["flavor"] = a.nodeIdentity.Flavor
	}
	payload := map[string]any{
		"node": nodePayload,
	}

	// Parse database info from DSN, then ASK THE DATABASE for the rest.
	//
	// The DSN carries where the database is; only the connection carries what
	// it IS. `engineVersion`, `extensions` and `extensionVersions` were
	// declared on v1:cluster:database and written by nothing (memql#4766) --
	// not because they were hard to obtain but because nothing had asked.
	if dbInfo := parseDatabaseInfo(); dbInfo != nil {
		a.addDatabaseServerFacts(dbInfo)
		payload["database"] = dbInfo
	}

	// Include identity-provider info (non-secret fields only).
	if idpInfo := parseIdentityProviderInfo(); idpInfo != nil {
		payload["identityProvider"] = idpInfo
	}

	// The install's own domain, for the accounts seed (epic memql#4800).
	// MEMQL_DOMAIN is the ONE domain input (#4222 / #3593); the seed uses it to
	// prepopulate `v1:accounts:account:self.domain`, which is the only field of
	// the owner's own company a boot can honestly fill.
	//
	// Forwarded here rather than read in the automation because a DSL body has
	// no environment access -- the startup payload is the seam every other boot
	// fact already travels on, and memql#4766's whole finding was that a fact
	// the payload could carry and did not is a field that stays empty forever.
	//
	// Empty when unset, and the automation coalesces: an install with no
	// MEMQL_DOMAIN gets a company row with no domain, which is true, rather
	// than a localhost placeholder somebody has to notice and delete.
	payload["domain"] = strings.TrimSpace(os.Getenv("MEMQL_DOMAIN"))

	payload["region"] = firstNonEmptyStr(os.Getenv("MEMQL_REGION"), "local")

	// Include the deploy provider / cloud target (#1872) so cluster
	// bootstrap can stamp it on the v1:cluster:cluster row.
	payload["provider"] = deployProvider()

	// Include the deployment id (#1873) so registerNode can stamp it
	// (plus provider/region, already on this payload) on the
	// v1:cluster:node row -- tying every node to the deployment that created
	// it. MEMQL_DEPLOYMENT_ID is injected per-deploy by the rollout (k8s
	// downward API from the pod/rollout template hash). Falls back to
	// "local" in dev so the node row always carries a non-empty deploymentId
	// (a single logical local deployment), satisfying the #1873 acceptance
	// criterion and the orphan-detection contract (nodesNotInDeployment).
	payload["deploymentId"] = firstNonEmptyStr(os.Getenv("MEMQL_DEPLOYMENT_ID"), "local")

	a.eventBus.Publish(events.Event{
		Topic:   events.TopicSystemStartup,
		Kind:    events.KindSystemStartup,
		Payload: payload,
	})

	a.Logger.Info("system.startup event emitted",
		"node_type", string(a.nodeIdentity.Type),
		"node_id", a.nodeIdentity.ID,
	)
}

// EmitSystemShutdown publishes the system.shutdown event.
func (a *App) EmitSystemShutdown() {
	if a.eventBus == nil || a.nodeIdentity == nil {
		return
	}

	a.eventBus.Publish(events.Event{
		Topic: events.TopicSystemShutdown,
		Kind:  events.KindSystemShutdown,
		Payload: map[string]any{
			"node": map[string]any{
				"id":   a.nodeIdentity.ID,
				"type": string(a.nodeIdentity.Type),
			},
		},
	})
}

// parseDatabaseInfo extracts non-secret database metadata from the DSN env var.
func parseDatabaseInfo() map[string]any {
	dsn := os.Getenv("MEMQL_DATABASE_DSN")
	if dsn == "" {
		return nil
	}

	u, err := url.Parse(dsn)
	if err != nil {
		return nil
	}

	info := map[string]any{
		"host":   u.Hostname(),
		"dbName": strings.TrimPrefix(u.Path, "/"),
		"engine": "postgresql",
	}
	if port, ok := databasePortFromDSN(u); ok {
		info["port"] = port
	}

	// Extract sslmode from query params.
	if sslMode := u.Query().Get("sslmode"); sslMode != "" {
		info["sslMode"] = sslMode
	}

	return info
}

// defaultPostgresPort is what a DSN naming no port connects to, so it is what
// the row should record for one.
const defaultPostgresPort = 5432

// databasePortFromDSN reads the DSN's port as a NUMBER.
//
// It is a number here rather than at any later layer because there is no later
// layer that could make it one (memql#4926). `createDatabase` declares
// `port int`; an automation step renders its resolved arguments back into
// MemQL source text, and a Go string is rendered QUOTED -- so a string here
// arrives at argument validation as `port: "5432"` and is refused. The
// automation's own `port: database.port ?? 5432` cannot rescue it either: `??`
// falls through on absent or blank, and `"5432"` is neither, so the int
// literal on the right is never reached. The refusal stops the whole
// `bootstrapCluster` run, taking `idpRecord` and the cluster cross-link with
// it, on every bff start.
//
// `net/url` has already refused a port that is not all digits, so the only
// value that fails to parse here is one too large to be a port. That is a DSN
// no node connected through, and it answers `false` rather than a fabricated
// 5432 -- an absent key leaves the mutation to stamp its own default, and
// nothing on the payload claims a reading that was never taken.
func databasePortFromDSN(u *url.URL) (int, bool) {
	raw := strings.TrimSpace(u.Port())
	if raw == "" {
		return defaultPostgresPort, true
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return port, true
}

// addDatabaseServerFacts fills the fields only the live connection knows:
// the engine version and the installed extensions (memql#4766).
//
// BEST-EFFORT, AND SILENT ON FAILURE BY DESIGN. This runs on the startup path
// of every node; a database that cannot answer `version()` is a cluster with
// much louder problems than an unpopulated topology row, and failing the
// startup event here would turn a cosmetic gap into an outage. Each field is
// probed independently for the same reason -- an unreadable pg_extension must
// not cost the engine version.
//
// The extension read is the same shape component/database/timescaledb.go
// already uses at boot; this one is unfiltered because the row's purpose is to
// record what the cluster HAS, not to check for one name.
func (a *App) addDatabaseServerFacts(info map[string]any) {
	if a == nil || info == nil {
		return
	}
	db := a.BunDB()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// `server_version` rather than `version()`: the latter is a sentence
	// ("PostgreSQL 16.4 on aarch64-...") and the field documents itself with
	// the example "16.4".
	var serverVersion string
	if err := db.NewSelect().
		ColumnExpr("current_setting('server_version')").
		Scan(ctx, &serverVersion); err != nil {
		a.Logger.Warn("cluster topology: could not read the database engine version", "error", err)
	} else if v := strings.TrimSpace(serverVersion); v != "" {
		info["engineVersion"] = v
	}

	type extRow struct {
		Name    string `bun:"name"`
		Version string `bun:"version"`
	}
	var rows []extRow
	if err := db.NewSelect().
		TableExpr("pg_extension AS e").
		ColumnExpr("e.extname AS name").
		ColumnExpr("e.extversion AS version").
		OrderExpr("e.extname").
		Scan(ctx, &rows); err != nil {
		a.Logger.Warn("cluster topology: could not read the installed extensions", "error", err)
		return
	}
	// Both shapes are written, because they answer different questions and the
	// concept declares both: `extensions` is "what is installed" (a list a
	// surface can render or search), `extensionVersions` is "at which
	// version" (a map keyed by the same names).
	names := make([]string, 0, len(rows))
	versions := make(map[string]any, len(rows))
	for _, row := range rows {
		if row.Name == "" {
			continue
		}
		names = append(names, row.Name)
		versions[row.Name] = row.Version
	}
	if len(names) > 0 {
		info["extensions"] = names
		info["extensionVersions"] = versions
	}
}

// parseIdentityProviderInfo extracts non-secret identity-service
// metadata for the v1:cluster:identityProvider row stamped on
// system.startup. Returns nil when no verifier is configured (dev /
// no-auth) so the cluster row is omitted rather than carrying a
// half-populated entry.
func parseIdentityProviderInfo() map[string]any {
	baseURL := strings.TrimRight(os.Getenv("MEMQL_IDENTITY_VERIFIER_BASE_URL"), "/")
	if baseURL == "" {
		// Identity binaries set MEMQL_IDENTITY_BASE_URL instead (they don't
		// verify against a remote JWKS — they own the keys). Fall back
		// to that so the row populates correctly on identity nodes.
		baseURL = strings.TrimRight(os.Getenv("MEMQL_IDENTITY_BASE_URL"), "/")
	}
	if baseURL == "" {
		return nil
	}

	info := map[string]any{
		"name":         firstNonEmptyStr(os.Getenv("MEMQL_IDENTITY_BRAND_NAME"), "MemQL Identity"),
		"providerType": "oidc",
		"issuerUrl":    firstNonEmptyStr(os.Getenv("MEMQL_IDENTITY_VERIFIER_EXPECTED_ISSUER"), baseURL),
	}
	if aud := firstNonEmptyStr(os.Getenv("MEMQL_IDENTITY_VERIFIER_AUDIENCE"), os.Getenv("MEMQL_IDENTITY_JWT_AUDIENCE")); aud != "" {
		info["acceptedAudiences"] = []string{aud}
	}
	if jwksURL := firstNonEmptyStr(os.Getenv("MEMQL_IDENTITY_VERIFIER_JWKS_URL"), os.Getenv("MEMQL_IDENTITY_JWKS_URL")); jwksURL != "" {
		info["jwksUrl"] = jwksURL
	}
	return info
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// deployProvider is the deploy target / cloud provider stamped on the
// v1:cluster:cluster row and the system.startup payload (#1872).
//
// MEMQL_DEPLOY_PROVIDER is the whole input, and an unset value stays EMPTY.
// It used to be an override with a fallback DERIVED from MEMQL_ENVIRONMENT --
// development meant local Docker, anything else meant AKS -- and epic
// memql#3943 removed that variable along with the concept. Local-vs-cloud is
// what survived it: a deploy TARGET, which the parity standard keeps, and which
// was always stated separately from the environment.
//
// Nothing is guessed in its place. `v1:cluster:cluster.provider` already
// documents itself as "Empty until stamped by the deploy driver", so an unset
// value reads as "nobody said" rather than as a claim about where this node
// runs -- and deploycontrol's own default (azure, deployment_store.go) governs
// the records that actually gate a deploy.
func deployProvider() string {
	return strings.TrimSpace(os.Getenv("MEMQL_DEPLOY_PROVIDER"))
}

// wireNodeSelfStatus gives every role, including edge/identity fallback
// bootstraps, an authoritative stored heartbeat independent of gossip.
func (a *App) wireNodeSelfStatus(identity *node.Identity, lifecycle *node.NodeLifecycle) *node.SelfStatusWriter {
	writer := node.NewSelfStatusWriter(identity, lifecycle, a.engine, a.Logger)
	if writer != nil {
		a.Dependencies = append(a.Dependencies, writer)
	}
	return writer
}
