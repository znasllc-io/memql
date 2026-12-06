package app

import (
	"os"

	"github.com/znasllc-io/memql/component/node"
	"github.com/znasllc-io/memql/integrations/workbench"
)

// wireWorkbenchForwarding installs the cross-node workbench dispatch
// path on agent and workbench binaries. Called from cluster.go after
// the NodeServer + PeerManager are constructed.
//
// Agent node (originator):
//   - When MEMQL_WORKBENCH_REMOTE is truthy, build a ForwardRouter
//     bound to the PeerManager, register it as the inbound response
//     sink on NodeServer + ParentConnector + a workbench-narrowed
//     WorkerDialer, and wire it into the local workbench Integration
//     so handleDispatchHost delegates instead of running locally.
//   - When MEMQL_WORKBENCH_REMOTE is not set, this is a no-op and
//     the integration keeps its single-node MVP behavior (local
//     dispatch against the agent node's own disk).
//
// Workbench node (receiver):
//   - Build a ForwardHandler wrapping the local workbench Integration
//     and install it on NodeServer so inbound
//     WorkbenchForwardRequest envelopes dispatch into the same six
//     action handlers (exec / fs_read / fs_write / fs_list /
//     fs_stat / http_fetch) used in single-node mode, and the four
//     pipeline actions into this node's pipeline runner
//     (workbenchForwardHandler).
//
// All other node types: no-op.
func (a *App) wireWorkbenchForwarding(
	nodeIdentity *node.Identity,
	peerMgr *node.PeerManager,
	nodeServer *node.NodeServer,
	parentConnector *node.ParentConnector,
) {
	if nodeIdentity == nil {
		return
	}

	integ := a.lookupWorkbenchIntegration()

	switch nodeIdentity.Type {
	// THE BFF ROUTES TOO, since epic memql#4900. It is not an agent and holds
	// no tool loop -- what it holds is packageDeploy, which the OS calls and
	// which now builds. Without this case the bff's workbench integration has
	// no router, `remote` is whatever its env says, and a build would run on
	// the bff pod: somebody else's npm postinstall in the process that holds
	// this cluster's front door. The env half is deploy/k8s/components/
	// engine-bff/bff.yaml, which sets MEMQL_WORKBENCH_REMOTE and names the
	// peer; with the flag unset this case installs a router that is simply
	// never consulted.
	case node.NodeTypeAgent, node.NodeTypeBFF, node.NodeTypeUTCP:
		// Only wire the remote path when explicitly enabled. Without
		// the env var the agent keeps the MVP behavior: local dispatch
		// against /var/lib/memql/workbenches on its own disk.
		if !workbenchRemoteEnabled() && nodeIdentity.Type != node.NodeTypeUTCP {
			a.Logger.Info("workbench forwarding: MEMQL_WORKBENCH_REMOTE not set; agent will dispatch locally")
			return
		}
		if peerMgr == nil {
			// Loud, because since memql#3506 this is no longer a
			// degrade-to-local: with the remote flag set and no router
			// wired, every workbench call on this node REFUSES. That is
			// the intended outcome (an operator who asked for isolation
			// should not silently get the agent's own disk), but it is
			// not a warning anyone should have to infer from tool errors.
			a.Logger.Error("workbench forwarding: MEMQL_WORKBENCH_REMOTE is set but peerMgr is nil; " +
				"no remote wiring is possible, so every workbench call on this node will be refused")
			return
		}
		forwarder := workbench.NewForwardRouter(peerMgr, a.Logger)
		if nodeServer != nil {
			nodeServer.SetWorkbenchForwardResponseSink(forwarder)
		}
		if parentConnector != nil {
			parentConnector.SetWorkbenchForwardResponseSink(forwarder)
		}
		// The router needs an OUTBOUND stream to send on: accepting inbound
		// ones only yields a server-side handle, and the forward envelope is
		// a client->server message.
		//
		// REUSE THE DIALER THIS NODE ALREADY HAS, if it has one. The bff is
		// the case that makes this matter: cluster.go already builds it an
		// unfiltered WorkerDialer for the AI and deploy-control routes, and
		// that dialer dials every seed in MEMQL_WORKER_PEERS -- which, since
		// this epic added the workbench to that list, already includes the
		// workbench. Adding a second dialer here would open a second outbound
		// stream to the same peer from the same process, with two reconcile
		// loops racing over one connection set and two identically-named
		// event-bus subscriptions behind them.
		//
		// Fleet forwarding runs first on agents and narrows their dialer to
		// sibling agents. Add workbenches to that set; reusing only its response
		// sink leaves every workbench undialed and eventually reaped as gossip.
		if existing := a.existingWorkerDialer(); existing != nil {
			existing.IncludeDialTypes(node.NodeTypeWorkbench)
			existing.SetWorkbenchForwardResponseSink(forwarder)
		} else if dialer := node.NewWorkerDialer(
			nodeIdentity,
			peerMgr,
			a.engine,
			a.eventBus,
			a.workerPeerSeedsFromEnv(),
			a.Logger,
		); dialer != nil {
			dialer.SetDialTypes(node.NodeTypeWorkbench)
			dialer.SetWorkbenchForwardResponseSink(forwarder)
			a.Dependencies = append(a.Dependencies, dialer)
		}
		if integ != nil {
			integ.SetForwardRouter(forwarder)
			a.wirePipelinesReadiness(forwarder)
			a.Logger.Info("workbench forwarding: agent will dispatch to remote workbench peers")
		} else {
			a.Logger.Error("workbench forwarding: MEMQL_WORKBENCH_REMOTE is set but the workbench " +
				"integration was not found; the router cannot be installed, so every workbench call " +
				"on this node will be refused")
		}

	case node.NodeTypeWorkbench:
		if integ == nil {
			a.Logger.Warn("workbench node: integration plug-in not materialized; cannot wire forward handler")
			return
		}
		if nodeServer == nil {
			a.Logger.Warn("workbench node: NodeServer nil; inbound dispatches will be unhandled")
			return
		}
		nodeServer.SetWorkbenchForwardHandler(a.workbenchForwardHandler(integ))
		a.Logger.Info("workbench node: forward handler installed on NodeService.Stream",
			"pipelineRunner", a.pipelineRunner != nil)
	}
}

// workbenchForwardHandler is the workbench node's forward handler: the local
// integration's actions, and the four pipeline actions (epic memql#5478)
// answered by this node's runner -- the one the workbench's integrations phase
// built, or none on a node that cannot run steps, which answers every one of
// them pipelines_not_configured.
//
// The one place a workbench handler is made, so none can be made without the
// runner (TestTheWorkbenchNodeInstallsItsPipelineRunner). a.pipelineRunner is
// a nil INTERFACE when unset, never a typed nil: the handler refuses a nil
// runner and would call a typed nil.
func (a *App) workbenchForwardHandler(integ *workbench.Integration) *workbench.ForwardHandler {
	handler := workbench.NewForwardHandler(integ, a.Logger)
	handler.SetPipelineRunner(a.pipelineRunner)
	return handler
}

// existingWorkerDialer returns the WorkerDialer this node has already
// installed, or nil.
//
// Found by TYPE in a.Dependencies rather than kept in a field, because the two
// places that build one are in different files and neither owns the other. A
// field would be a third place for them to disagree about which is current.
func (a *App) existingWorkerDialer() *node.WorkerDialer {
	for _, dep := range a.Dependencies {
		if dialer, ok := dep.(*node.WorkerDialer); ok {
			return dialer
		}
	}
	return nil
}

// lookupWorkbenchIntegration walks the engine's IntegrationProvider
// registry to find the workbench plug-in instance. Returns nil if
// the plug-in didn't register (e.g. anchor missing) or if the
// engine isn't available.
func (a *App) lookupWorkbenchIntegration() *workbench.Integration {
	if a.engine == nil {
		return nil
	}
	provider := a.engine.IntegrationByName("workbench")
	if provider == nil {
		return nil
	}
	if integ, ok := provider.(*workbench.Integration); ok {
		return integ
	}
	return nil
}

// workbenchRemoteEnabled mirrors the integration's env-var parsing
// so the cluster wiring and the dispatch path agree on the toggle.
func workbenchRemoteEnabled() bool {
	v := os.Getenv("MEMQL_WORKBENCH_REMOTE")
	switch v {
	case "1", "true", "TRUE", "True", "yes", "YES", "Yes", "on", "ON", "On":
		return true
	default:
		return false
	}
}
