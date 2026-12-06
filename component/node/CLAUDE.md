# Node - Distributed Node System

**Purpose:** Inter-node communication, peer discovery, and bootstrap strategy for MemQL cluster mode
**Language:** Go
**Proto:** `node.proto` (NodeService gRPC bidirectional stream)

---

## Overview

MemQL uses **Go build tags** to compile separate binaries for each node type.
Each binary includes only the code relevant to its purpose. The node type is
determined at compile time via `node.CompiledNodeType()`, and for a TAGGED
binary that is the whole answer -- `MEMQL_NODE_TYPE` cannot override it, and a
value that disagrees is warned and ignored (memql#5115). The env var selects
the type for the UNTAGGED (default BFF) build only, where a non-mesh value is
honoured verbatim rather than falling back to bff. `CompiledNodeTypeIsTagged()`
is what separates the two cases: an untagged build also compiles as bff, so the
type alone cannot tell a binary that CHOSE bff from one that defaulted to it.

See [docs/public/build/build-tags.md](../../docs/public/build/build-tags.md) for full build tag documentation.

In the default build (no tags), BFF code is included.

---

## Node Types

The role set is DATA: `roles.go` holds one `NodeRole{Type, Description, Mesh}`
per role -- identity, bff, utcp, agent, planner, workbench, edge -- and every
other spelling of the set is held to it. `ValidNodeTypes` is derived from the
`Mesh` column; `roles_test.go` pins identity and edge as the non-mesh pair and
holds `app/build_<type>.go`, `ENGINE_NODE_TYPES` and the root `arch.yaml` to
the table, and `scripts/ci/node_type_lists_test.go` holds the rest (the
deny-lists, `compiled_<type>.go`, the CI and release matrices, the
Deployments) to the build files. `cmd/platformgraph` writes the table into the
embedded platform graph (memql#5727). Change a role there, not here.

---

## Directory Structure

```
component/node/
├── CLAUDE.md              # This file
├── identity.go            # NodeType enum, Identity struct, env var parsing
├── roles.go               # NodeRole table: the role set, its descriptions, the mesh column
├── lifecycle.go           # NodeLifecycle state machine (Starting/Ready/Draining/Stopped, #1268)
├── node.proto             # NodeService proto (23 message types)
├── generate.go            # protoc go:generate directive
├── gen/                   # Generated gRPC code
│   ├── node.pb.go
│   └── node_grpc.pb.go
├── peer.go                # PeerManager -- in-memory peer table with liveness
├── connection.go          # peerConnection -- gRPC stream with reconnect backoff
├── server.go              # NodeServer -- gRPC server for NodeService
├── stream_handler.go      # nodeService -- stream message dispatch
├── inbound_stream.go      # inboundStream -- the PUSH half of an accepted stream:
│                          #   bounded outbox + its own sender goroutine (memql#5340)
├── eventbridge.go         # EventBridge -- bridges local events.Bus across nodes
├── eventbridge_bus.go     # EventBridge channel-based publish path
├── eventbridge_fastpath.go # Mesh push fast-path over the delivery substrate
├── eventbridge_thin.go    # A row too large to broadcast leaves without its largest fields
├── routing.go             # Event routing rules (block/forward/broadcast)
├── routing_automation_run.go # Routing rules for automation-run events
├── dedup.go               # Dedup window for distributed events; remembers the
│                          #   shortest route each event arrived by (memql#5341)
├── bootstrap.go           # NodeBootstrap interface, BootstrapFor() factory, DiscoverPeerAddress()
│                          #   bootstrap_{bff,voice,cognition,agent,planner,
│                          #   utcp,workbench,token}.go -- per-type bootstraps
├── capability_router.go   # Route capability lookups across the mesh
├── parent_connector.go    # ParentConnector -- child dials its MEMQL_PARENT_ADDRESS
├── worker_dialer.go       # WorkerDialer -- BFF opens outbound streams to workers
│                           # (seeded by MEMQL_WORKER_PEERS, reconciled via v1:cluster:node
│                           # events + 30s ticker)
├── auth.go                # Node-to-node auth helpers
├── chat_reply_delivery.go # Chat-reply concept delivery over the substrate
├── chat_reply_registry.go # RegisterChatReplyConcept registry
├── client_tool_rpc.go     # Client-tool relay RPC plumbing
├── compiled_*.go          # Build-tag-selected compiled node type + its
│                          #   `tagged` flag, one file per node type
│                          #   (agent/bff/edge/identity/utcp/planner/
│                          #   workbench) + compiled_default.go fallback.
│                          #   The set is gated against app/build_<type>.go
│                          #   by scripts/ci/node_type_lists_test.go
├── delivery_retention.go  # Substrate delivery retention/backlog bounds
├── delivery_store_pg.go   # Postgres-backed outbox+cursor store
├── delivery_substrate.go  # DeliverySubstrate: Publish/Subscribe/Ack contract
├── forwarded_authority.go # Mandatory ForwardedAuthority carried on AiForwardRequest
├── plan_delivery.go       # Plan-scoped delivery helpers
├── reconciler.go          # Peer/worker reconciliation loop; its leader's tick runs the three purges below
├── readiness_row_purge.go # A stopped node's readiness rows: on retire, and a ten-minute sweep
├── status_history_purge.go # Superseded heartbeat versions, an hour after they were superseded
├── stopped_node_purge.go  # A node stopped longer than MEMQL_NODE_STOPPED_RETENTION_HOURS (a week):
│                          #   every version + its memory_liveness observation, after the two above
├── status_writer.go       # Node status/heartbeat writer
├── self_status_writer.go  # This node's own row, once a minute, with its mesh report
├── stream_channel.go      # Streaming-over-substrate primitive (RoutingKey, Deliverable)
├── stream_lifecycle.go    # Typed Start/Delta/Complete lifecycle over stream_channel.go
└── substrate_rpc.go       # RPC-over-substrate primitive
```

---

## Key Components

### Identity (`identity.go`)
Reads `MEMQL_NODE_TYPE`, `MEMQL_NODE_ADDRESS`, `MEMQL_NODE_ID`
from environment. Defaults to BFF. `MEMQL_PARENT_ADDRESS` is an optional
fallback for peer discovery; the primary mechanism is DB-based discovery.

### PeerManager (`peer.go`)
In-memory peer table indexed by node ID and node type. Tracks liveness via heartbeat
timestamps. Removes stale peers after configurable timeout. `AttachConnection(nodeId,
conn)` / `DetachConnection(nodeId)` bind an outbound `*peerConnection` onto a
`PeerEntry` so callers (AiForwardRouter, EventBridge, CapabilityRouter) can
`Send` on it. Only peers this node is the client for have `Connection != nil`.
The PeerManager also owns THIS node's `NodeLifecycle` (`Lifecycle()`); the
heartbeat builders read `Lifecycle().Health()` so the advertised gossip health
tracks the node's own lifecycle state.

### NodeLifecycle (`lifecycle.go`, memql#1268)
The node's explicit, self-asserted operational state machine -- distinct from
`common.Lifecycle` (component start/stop machinery) and from a peer's observed
`NodeHealthStatus`. States and legal forward edges:

```
Starting -> Ready -> Draining -> Stopped
```

There is no backward edge (a node never un-drains; `Stopped` is terminal);
`Transition` guards illegal edges and returns an error, leaving the state
unchanged. Idempotent self-edges (`X -> X`) are no-ops. `NodeLifecycle` is
concurrency-safe (the node is multi-goroutine) and notifies an optional
observer on every actual change.

How it is wired (`app/cluster.go` + `app/run.go`):

- **Boot:** the PeerManager constructs the lifecycle in `Starting`.
- **Ready (memql#1269):** `app.MarkNodeReady()` flips to `Ready` only AFTER
  every dependency has signalled `Ready()` (DB, engine, mesh registration
  actually up), bounded by `DefaultStartupReadyTimeout` -- so the node never
  advertises Ready / readiness-200 while deps are still wiring up.
- **Draining (memql#1269):** `app.BeginNodeDrain()` flips to `Draining` on the
  shutdown signal. `Run` keeps serving for the endpoint-removal window
  (`MEMQL_SHUTDOWN_DRAIN_DELAY`) and waits, bounded by
  `MEMQL_SHUTDOWN_GRACE_PERIOD`, for in-flight user streams
  (`server.ActiveStreams`); anything outliving the grace is cut at the deadline
  by the bounded #1119 `GracefulStop`.
- **Operator-triggered drain (memql#1270):** the SAME drain, initiated by an
  owner/admin instead of by SIGTERM (epic decision #4: one mechanism, two
  triggers). `NodeMaintenanceMsg` on `MemqlService.Stream` ->
  owner/admin-gated `handleNodeMaintenance` -> `app.RequestOperatorDrain`,
  which closes the channel `app.Run`'s wait path selects on alongside the OS
  signal. **There is no separate drain code.** `scripts/cluster/rolling-drain`
  fires the per-node trigger; `rolling-drain.sh` drains one replica at a time,
  waiting for a Ready replacement before the next.
- **Stopped (memql#1269):** `app.MarkNodeStopped()` at the END of the drain,
  immediately before the dependency Stop sweep, so the node leaves the mesh
  cleanly Stopped rather than vanishing mid-Draining.
- **New mesh streams are refused once Draining:** `drainGateStreamInterceptor`
  (`server.go`) runs AHEAD of the auth chain and answers a new
  `NodeService.Stream` `Unavailable` while the lifecycle is Draining or
  Stopped. The pool is released before the Stop sweep (memql#1875) but the
  listener stays open until the sweep reaches the NodeServer, and a stream
  admitted in between failed the node-token revocation lookup (a database
  read) as an AUTH refusal, sending the peer to re-mint. Streams opened before
  the drain keep being served. Gate: `server_drain_gate_test.go`.
- **Both gRPC servers own a ctx-driven, bounded stop.** The Stop sweep shares
  ONE 30s context, so a Stop that waits out its deadline hands every later
  dependency an expired one and they all log `failed to stop` in the same
  instant. NodeServer got the fix in #1119; the MemqlService server
  (`component/grpc`) kept a bare `Serve` until 2026-10 and hung every drain
  for the full budget. A new `common.Lifecycle` component whose Run hook
  blocks on something ctx does not end has the same defect.
- **Gossip advertisement:** `LifecycleState.Health()` maps onto the existing
  `NodeHealthStatus` wire enum (Starting->CONNECTING, Ready->HEALTHY,
  Draining->DRAINING, Stopped->STOPPED), stamped by both the outbound
  heartbeat and `buildServerHeartbeat`. Peers therefore route AROUND a Draining
  node at once instead of after a missed-heartbeat timeout. A connection with
  no lifecycle source still advertises HEALTHY.
- **Readiness != liveness:** an observer bridges `Draining`/`Stopped` to
  `component/server.SetDraining(true)`, so `/healthz` + `/readyz` report 503
  while `/livez` (pure liveness, #1117) stays 200. A draining node is
  de-routed, NOT liveness-killed.

### WorkerDialer (`worker_dialer.go`, BFF-only)
On BFF binaries, opens one outbound NodeService stream per worker-type peer
(voice, agent, cognition, planner). Targets are reconciled from two sources:

1. **Static seeds** in the `MEMQL_WORKER_PEERS` env var
   (format: `voice=voice:50059,agent=agent:50055,...`), used for
   deterministic first-boot before the DB has any worker rows.
2. **DB discovery** against `v1:cluster:node`, event-driven via
   subscriptions on `graph.node.created._system.v1:cluster:node` and
   `graph.node.updated._system.v1:cluster:node`, with a 30s ticker as
   fallback.

Each dial re-uses `peerConnection` (the same type ParentConnector uses). On
`NodeWelcome` the worker is registered as `Monitored` in `PeerManager` and its
connection is bound via `AttachConnection` so `AiForwardRouter.Forward` finds a
live `Send` handle. Inbound `AiForwardResponse` messages on any managed stream
are dispatched to the `AiForwardResponseSink` (set by `app/cluster.go` on BFF
binaries), and an `EventForward` the worker PUSHES down the stream goes to the
PeerManager's event sink like every other arrival (memql#5340).

### ParentConnector (`parent_connector.go`)
Installed when the node has a parent address: `MEMQL_PARENT_ADDRESS`, or one
`DiscoverPeerAddress` read from the topology at boot. Dials that parent and
keeps a single outbound NodeService stream open. A DISCOVERED parent is a pod
address, so after `parentUnreachableAttempts` unanswered dials the connector
re-resolves one from the topology (skipping the address that stopped
answering) instead of redialling a pod its rollout replaced. A configured
address is a Service and is redialled forever. Complementary to
WorkerDialer: WorkerDialer runs on the BFF for outbound fan-out to workers,
ParentConnector runs on any node with a configured upstream.

The `run` hook is a **supervising reconnect loop** (memql#1246): a lost parent
stream -- even a clean/transient one while the parent (e.g. identity) is itself
rolling -- does NOT terminate the hook. If it did, the component framework would
flip `IsRunning()` false permanently (ParentConnector is a `/healthz`
dependency), wedging the pod at readiness 503 / `0-1` until a manual delete (the
exact #1246 outage). Instead it re-dials with backoff until the context is
cancelled (Stop), so readiness reflects serving-capability (the node reconnects
on its own) rather than "every mesh dependency is currently connected".

### EventBridge (`eventbridge.go`, `eventbridge_bus.go`)
Subscribes to local `events.Bus` with `#` pattern and puts every event a routing
rule forwards on the mesh. When `SetWiring()` is configured, an event heard from
a peer is published via `bus.EventPublishCh` instead of `localBus.Publish()`,
with fallback to direct publish if the channel is full.

**A broadcast reaches every node holding ANY stream to the mesh, exactly once**
(epic memql#5338; rulings in
[the design record](../../docs/superpowers/specs/2026-09-22-mesh-event-delivery-design.md)).
Before it, forwarding followed only the OUTBOUND dials, and the nodes nobody
dialed -- the product bff, the edge, the utcp -- heard nothing, ever. Now:

- **Every stream carries events both ways.** `nodeService.Stream` attaches an
  `inboundStream` to the PeerManager once the handshake completes, and pushes
  down it. `PeerManager.eventTarget` picks ONE transport per peer: the live
  dialed connection, else the newest open accepted stream, else the dialed
  connection while it reconnects.
- **One entry point for an arrival.** `NewEventBridge` registers the bridge as
  the PeerManager's event sink; the NodeServer, the ParentConnector and the
  WorkerDialer all call `PeerManager.receiveEvent`, which lands in
  `EventBridge.ReceiveForward`. There is no per-component setter to forget.
- **Published once, relayed once.** Dedup runs FIRST: a first sighting is
  published and relayed to every participant but the sender and the origin; a
  repeat is dropped, unless it came by a strictly SHORTER route, in which case
  it is relayed again and never republished. No loop to prevent, on any
  topology (`TestFloodingIsExactlyOnceOnArbitraryTopologies`).
- **`hops` replaced `ttl`.** `EventForward.hops` (9) counts links travelled,
  the origin sending 1; nothing is relayed past `meshMaxHops` (16). `ttl` (7)
  and `EventAck` (31) are reserved. During a rolling update a pre-epic node
  reads the absent `ttl` as expired: old pods are deaf to new pods for the
  rollout, never a storm. Do not reintroduce `ttl` "for old readers".
- **Identity sends and never hears.** `meshEventParticipants` keeps it out as
  a target; its own events leave down the streams the bffs open to it.
  `DiscoverPeerAddress` never picks an identity row as a parent.

The mesh is still BEST-EFFORT: a peer with no live stream at that moment
misses the event and nothing queues it. A consumer that must eventually be
right on every node keeps its own floor -- the readiness recompute loop's retry
and safety net, held by
`TestEveryReadinessParticipantConvergesWhateverTheMeshDelivers`
(`readiness_mesh_hop_test.go`).

**A row event may not weigh more than 128 KiB on the wire**
(`eventbridge_thin.go`, the 2026-11-01 incident). Each replica decodes about
seven copies of every broadcast, so a large row costs every replica at once: a
308 KB value in a step's journal row was about 100 MiB of allocation per event
per replica, and a handful of runs took two nodes down. Over the limit, the copy on the mesh
drops its largest fields and carries `events.PayloadOmittedFieldsKey`. The store
and the writer's own bus keep the whole row; a live view gets an id-only
notification and re-reads; an automation does not fire on the copy, because its
claim key hashes the payload and it would run twice. **Read a field off a remote
graph event only if it is small, or re-read the row.** `Event.PayloadThinned()`
says which you hold.

**Every node reports what it hears.** The bridge's counters feed
`memql_mesh_events_total{outcome}` and `memql_mesh_copies_total{transport,
result}` (`component/metrics/mesh.go`), and `MeshReport()` is written onto the
node's own `v1:cluster:node` row as `mesh` by the self heartbeat
(`SelfStatusWriter.SetMeshReporter`, wired in `app/cluster.go`). MemQL OS reads
it in Cluster > Mesh. Operator doc:
[mesh-event-delivery.md](../../docs/public/operate/mesh-event-delivery.md).

**The gates.** `mesh_delivery_test.go` runs the cloud's dial topology over REAL
gRPC loopback streams and fails with the island named;
`mesh_relay_test.go` holds the suppression rules; and
`app/mesh_delivery_consumers_test.go` carries readiness, site invalidation and
a providers reload to every node through the transport.

Routing rules use `*` to match any partition segment in event topics. For example,
`graph.node.created.*.v1:cluster:*` matches cluster node creation in any partition.

> The mesh push is becoming a best-effort **fast-path** over a durable
> outbox+cursor delivery substrate (the star-topology delivery bug, epic
> memql#1259). Decision + delivery contract:
> [docs/internal/design/mesh-delivery-substrate-adr.md](../../docs/internal/design/mesh-delivery-substrate-adr.md)
> (spike memql#1262; backbone memql#1263).

### DeliverySubstrate (`delivery_substrate.go`, `delivery_store_pg.go`, memql#1263)
The durable outbox+cursor backbone the ADR pins. Producers `Publish` a
logically-addressed `Deliverable`; consumers `Subscribe(key, consumerID)` for an
ordered, replayed, deduped stream and `Ack` to advance a durable per-(key,
consumer) cursor. A brand-new consumer (no cursor row) starts at the key's
current high watermark by default; backlog replay is opt-in per subscription
via `WithReplayBacklog`, and retention bounds the replayable window
(memql#1328). Mesh fast-path hints (`HandleFastPath`) short-circuit latency
and feed the per-subscription dedup window; the cursor advances on the durable
path only. This is a library capability today -- constructing it in `app/` and
wiring the `EventBridge` fast-path + the WS-owning-replica consume loop lands
with the chat-reply migration (memql#1264).

### Stream channel (`stream_channel.go`, memql#1266)
Streaming over the substrate (token streaming + audio/transcription streaming).
A stream is modelled as its own logical key `RoutingKey{Kind:"stream", ID:<streamId>}`;
each chunk is a `Deliverable` whose substrate-assigned monotonic `Seq` IS the
per-stream ordering, the durable outbox is the replay/catch-up store, and the
bounded subscription channel + synchronous `Publish` are the backpressure floor.
`StreamPublisher` (worker side: `Append` / `Close` / `Fail`) produces ordered
chunks; `SubscribeStream` (BFF side) returns an ordered, replayed, deduped
`<-chan StreamChunk` + an `Ack`, so a WS owned by a replica that dies mid-stream
replays from its cursor on a different replica with no lost/reordered chunks.

### Stream lifecycle (`stream_lifecycle.go`, memql#1266)
The typed lifecycle layer that MIGRATES the two concrete streaming paths -- token
streaming (agent reply token deltas) + audio streaming (STT transcription
deltas) -- onto the `stream_channel.go` contract. Both share one shape:
`Start{opening metadata} -> Delta*{tokens / interim transcripts, in order} ->
Complete{final text} | Error | Cancel`. `StreamSession` (producer:
`Start`/`Delta`/`Complete`/`Fail`/`Cancel`) drives that lifecycle as ordered
substrate chunks; `SubscribeStreamFrames` (consumer) returns an ordered,
replayed, deduped `<-chan StreamFrame` whose frames carry the decoded
`StreamPhase` + the Start/Complete metadata, plus an `Ack`. Ordering,
exactly-once, backpressure, and replay-across-replica-restart are inherited
verbatim from the substrate stream contract; this layer adds only the lifecycle
phase + metadata envelope (a compact `<phase>\x1f<data>` string on the hot Delta
path, JSON only when a frame carries meta -- streaming is volume-sensitive, so
the common frame stays a string concat). Cross-replica + backpressure + lifecycle
+ cancel/error are proven in `stream_lifecycle_test.go` (race-enabled,
durable-store-only, mirroring the #1264 cross-replica style). This is the
node-library realization of "migrate token + audio onto the streaming contract",
at the same altitude as the sibling RPC migration (`substrate_rpc.go`, memql#1265).
The live grpc-handler cutover landed in memql#1266 (`component/grpc/ai_stream_substrate.go`):
the worker's `handleAiChatStream` (token deltas) + `ai_transcribe_stream.go` (audio
deltas) produce frames to `stream:<requestId>` via `StreamSession` instead of the
ad-hoc `AiForwardResponse` mesh push, and the WS-owning bff (`proxyAIStream`)
consumes them via `SubscribeStreamFrames` and renders the SAME wire messages back
to the browser. The trigger still rides the mesh forward (the bff Forward()s the
request; a bare terminal closes the inflight); only the streamed RESPONSE delivery
moves onto the durable substrate, so a streamed turn survives a mid-stream replica
switch. The cutover is gated on `streamProducerOverSubstrate()` (substrate wired
AND a forwarded worker session) on the producer side and `streamingOverSubstrate()`
+ bff-proxy on the consumer side, so single-binary / non-mesh keeps the direct push.

### NodeServer (`server.go`)
gRPC server implementing `NodeService.Stream`. Handles handshake (NodeHello/NodeWelcome),
heartbeats, peer introductions, spawn requests, event forwarding, capability queries.

### Node tokens: one mint per process (`identity.go`, `connection.go`)
A node mints its `class="node"` JWT once at boot (`EnsureBearerToken`). After
that it mints only in two cases, both under one process-wide lock: a peer
refused the token as a bad credential (`RefreshRejectedBearerToken`, the
memql#1521 key-rotation recovery), or the token has used 90% of its lifetime
(`BearerTokenForDial`). Two rules keep a refusal from turning into a mint
storm. A connection holding a token another connection already replaced is
handed the current one. And no process mints twice within
`nodeRemintMinInterval`, because a token that new was not refused for its key
or its age. The server half matters as much: a NodeServer that cannot finish
its revocation lookup (a draining pod after it released its database pool)
answers `Unavailable`, not `Unauthenticated`, so callers back off instead of
re-minting. A local rollout on 2026-09-28 minted ~2,900 tokens in 27 seconds
before both halves existed (`node_token_churn_test.go`).

### Connection lifecycle (CLI side)
The CLI's pool entry runs a per-connection heartbeat ticker plus a bounded
3-attempt dial cycle with linear backoff (15s → 30s → 45s). On stream loss the
entry transitions Connected → Backoff and re-enters the cycle automatically; the
user can short-circuit via Esc (cancel) or R (manual retry from stateFailed).
This CLI lives in the separate `memql-cockpit` repo (this repo has no `cli/`
directory) -- see that repo's `entryState` machine for the implementation.

### Bootstrap Strategy (`bootstrap.go`)
`BootstrapFor(nodeType)` returns a `NodeBootstrap` that creates the right dependencies
for each node type. Called from `app/cluster.go` during the cluster bootstrap phase.
`BootstrapContext` carries `Wiring *bus.Wiring` (optional) which is passed to EventBridge
via `SetWiring()` in all bootstraps.

---

## Topology

In a cluster the BFF acts as the **client** of each worker node for forwarding
purposes: `WorkerDialer` on the BFF opens one outbound stream per worker so that
`NodeClientMessage{AiForwardRequest}` can flow BFF->worker and the response
arrives as `NodeServerMessage{AiForwardResponse}` on the same stream. Workers
are servers for that traffic; each also dials one PARENT
(`MEMQL_PARENT_ADDRESS=bff-active:50058` on the agent, planner, workbench and
edge), which is why two nodes often hold two streams between them -- the case
`PeerManager.eventTarget`'s one-transport-per-peer rule exists for.

```
              BFF (WorkerDialer)
               │
    ┌──────────┼──────────┬──────────┐
    ▼          ▼          ▼          ▼
  Voice     Agent    Cognition    Planner
  :50059    :50055    :50054      :50056
```

EventBridge runs on every node and rides every stream in both directions --
the ones a node dialed (WorkerDialer, ParentConnector) and the ones dialed to
it (`inboundStream`) -- so a node linked to the mesh by any stream hears every
broadcast (memql#5338).

---

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `MEMQL_NODE_TYPE` | `bff` | Node type. UNTAGGED builds only -- a tagged binary is its tag (memql#5115) |
| `MEMQL_NODE_ID` | Generated UUID | Unique node identifier |
| `MEMQL_NODE_ADDRESS` | — | Advertised NodeService gRPC address |
| `MEMQL_PARENT_ADDRESS` | — | Optional upstream address for ParentConnector (when a node wants a single outbound stream to its "parent") |
| `MEMQL_WORKER_PEERS` | — | Comma-separated `type=address` list for first-boot dialing (e.g. `voice=voice:50059,agent=agent:50055`). Set on any node that runs a `WorkerDialer`: the bff (all dialable types), cognition + planner (narrowed to `agent`), and agent when `MEMQL_WORKBENCH_REMOTE=1` (narrowed to `workbench`). Dialable types: `agent`, `cognition`, `identity`, `planner`, `voice`, `workbench` — an entry naming anything else is ignored **with a boot-time WARN** (memql#3450). After DB discovery populates `v1:cluster:node`, this becomes a redundant seed. |
| `MEMQL_NODE_SERVICE_ADDRESS` | `:50052` | NodeService listen address |
| `MEMQL_NODE_LABELS` | — | Comma-separated key=value metadata |

---

## NodeService Proto

Single bidirectional stream. `NodeClientMessage` envelopes flow client->server
(NodeHello, NodeHeartbeat, AiForwardRequest, AiForwardCancel, etc.);
`NodeServerMessage` envelopes flow server->client (NodeWelcome, NodeHeartbeat,
PeerIntroduction, AiForwardResponse, etc.).

| Message | Direction | Purpose |
|---------|-----------|---------|
| NodeHello | Client -> Server | Handshake with identity |
| NodeWelcome | Server -> Client | Server's own node_id + peer table |
| NodeHeartbeat | Bidirectional | Liveness with health status (client + server-side tickers). `health` carries this node's advertised lifecycle state via `NodeLifecycle.Health()` (memql#1268). |
| PeerIntroduction | Bidirectional | Peer table updates |
| SpawnRequest/Result | Bidirectional | Node spawning |
| EventForward | Bidirectional | Distributed events, pushed down accepted streams too (memql#5340). Carries `hops`; `ttl` (7) and `EventAck` (31) are reserved |
| CapabilityQuery/Response | Bidirectional | Capability discovery |
| AiForwardRequest / AiForwardResponse / AiForwardCancel | C->S / S->C / C->S | BFF->worker AI/voice forwarding (see `component/grpc/ai_forward.go`) |
| NodeShutdown | Server -> Client | Graceful shutdown |

`QueryForward` / `QueryResponse` (tags 60) were the receive half of cross-node
MemQL query routing. **Removed in memql#2814** and the tags reserved.

The receive side is the only side that ever existed -- nothing in this repo's
history constructs a `QueryForward`, and the routing stub that would have driven
one (`query_proxy.go`, with `RegisterConceptOwnership`) was log-only and was
deleted in `ac3a751e`. It was removed rather than repaired because the repair on
offer was unsafe: it prescribed `auth.ForwardedClaimsFromIdentity` as the
producer recipe, and that recipe carries no `class` / `role_ceiling`, so
`applyBadgeRoleCeiling` (which clamps only when `class == "badge"`) never fired
and a forwarded badge session resolved an *unclamped* role.

**The mesh authority-propagation contract SHIPPED in memql#3205** (carrying
memql#2876), against the live AiForward path. It is no longer an open design
problem, and `auth.WithForwardedAuthorityContext` -- the deliberately-unwired
optional-claims carrier this paragraph used to point at -- is deleted with it:
two optional claims whose absence is indistinguishable from "no badge" cannot
carry a ceiling however they are sourced. The replacement is a **mandatory,
typed `ForwardedAuthority`** on `AiForwardRequest`, sourced from the session's
post-rotate state rather than the stream context, carrying `exp`, covering every
producer, and REFUSED by the receiver when it cannot be proven. Read
[the contract](../../docs/internal/design/mesh-forwarded-auth-contract.md)
before touching a forward.

Concept ownership is decided by routing rules plus build tags, not by a
forwarding registry.
