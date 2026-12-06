package node

import "github.com/znasllc-io/memql/core/common"

// UTCPBootstrap creates dependencies for an UTCP (Universal Tool Calling Protocol) node
// -- the protocol head that exposes a deployment's tool surface to external
// UTCP hosts (epic memql#1529). Like the workbench node it is a minimal mesh
// citizen: Engine + PeerManager + EventBridge + NodeServer (+ ParentConnector
// when an upstream is configured). It does NOT dial workers or run the
// AiForward outbound routing the BFF does; it speaks UTCP over its own
// transport (stdio in Phase 0) and reads the engine in-process.
type UTCPBootstrap struct{}

func (*UTCPBootstrap) NodeDependencies(ctx BootstrapContext) ([]common.Dependency, error) {
	peerMgr := NewPeerManager(ctx.Identity, ctx.Logger)
	installStatusWriter(peerMgr, ctx)
	eventBridge := NewEventBridge(ctx.Identity, ctx.EventBus, peerMgr, ctx.Logger)
	if ctx.Wiring != nil {
		eventBridge.SetWiring(ctx.Wiring)
	}
	nodeServer := NewNodeServer(ctx.Identity, peerMgr, ctx.Logger)

	deps := []common.Dependency{peerMgr, eventBridge, nodeServer}
	if pconn := NewParentConnector(ctx.Identity, peerMgr, ctx.Logger); pconn != nil {
		deps = append(deps, pconn)
	}
	return deps, nil
}

func (*UTCPBootstrap) Description() string {
	return "utcp (Universal Tool Calling Protocol server -- engine tool surface to external UTCP hosts)"
}
