// Package events provides an in-memory pub/sub event bus for MemQL.
package events

import (
	"time"
)

// Kind represents the type of event being emitted.
type Kind int

const (
	// KindUnspecified is the default/zero value.
	KindUnspecified Kind = iota
	// KindTelemetry is for telemetry/metrics events.
	KindTelemetry
	// KindMessage is for general message events.
	KindMessage
	// KindGraphUpdate is a generic graph update event.
	KindGraphUpdate
	// KindAIEvent is a generic AI event.
	KindAIEvent

	// KindNodeCreated is emitted when a graph node is created.
	KindNodeCreated
	// KindNodeDeleted is emitted when a graph node is deleted.
	KindNodeDeleted
	// KindNodeUpdated is emitted when a graph node is updated.
	KindNodeUpdated

	// KindQueryExecuted is emitted after a query completes.
	KindQueryExecuted

	// KindAICompletionStarted is emitted when an AI completion request starts.
	KindAICompletionStarted
	// KindAICompletionFinished is emitted when an AI completion request succeeds.
	KindAICompletionFinished
	// KindAICompletionError is emitted when an AI completion request fails.
	KindAICompletionError

	// KindSessionOpened is emitted when a streaming session is opened.
	KindSessionOpened
	// KindSessionClosed is emitted when a streaming session is closed.
	KindSessionClosed

	// KindAutomationStarted is emitted when an automation begins execution.
	KindAutomationStarted
	// KindAutomationCompleted is emitted when an automation completes successfully.
	KindAutomationCompleted
	// KindAutomationFailed is emitted when an automation fails.
	KindAutomationFailed
	// KindAutomationStepStarted is emitted when an automation step begins.
	KindAutomationStepStarted
	// KindAutomationStepCompleted is emitted when an automation step completes successfully.
	KindAutomationStepCompleted
	// KindAutomationStepFailed is emitted when an automation step fails.
	KindAutomationStepFailed

	// KindToolCalled is emitted when an UTCP tool is invoked.
	KindToolCalled
	// KindToolCompleted is emitted when an UTCP tool execution succeeds.
	KindToolCompleted
	// KindToolFailed is emitted when an UTCP tool execution fails.
	KindToolFailed

	// Cluster node events
	// KindClusterNodeRegistered is emitted when a node registers in the cluster.
	KindClusterNodeRegistered
	// KindClusterNodeDeregistered is emitted when a node leaves the cluster.
	KindClusterNodeDeregistered
	// KindClusterNodeHealthChanged is emitted when a node's health status changes.
	KindClusterNodeHealthChanged

	// Spawn events
	// KindSpawnRequested is emitted when a spawn request is received.
	KindSpawnRequested
	// KindSpawnCompleted is emitted when a node is successfully spawned.
	KindSpawnCompleted
	// KindSpawnFailed is emitted when a spawn request fails.
	KindSpawnFailed

	// KindSystemStartup is emitted when a node completes its bootstrap.
	KindSystemStartup
	// KindSystemShutdown is emitted when a node begins shutting down.
	KindSystemShutdown

	// KindCacheInvalidate is emitted on the dedicated cache-invalidation
	// channel (epic 5, issue 5.6 / memql#1970) alongside every graph
	// write, carrying the written row's concept so the result-cache
	// evictor can drop dependent cached results on every replica.
	KindCacheInvalidate

	// KindPreconditionMissed is emitted when a first-class automation
	// precondition (Epic 4 / memql#2139) evaluates false at the start of
	// an automation run. A miss is the clean self-healing repair trigger
	// AND the cross-machine portability signal: a literal that does not
	// hold on this machine is a precondition that misses here. The repair
	// loop (E4.4 / memql#2142) subscribes to the dedicated
	// healing.precondition.missed topic.
	KindPreconditionMissed

	// KindAuthoringPromote is emitted on the dedicated authoring-promote
	// broadcast channel (issue znasllc-io/memql-cockpit#232) when a plain
	// construct is durably promoted into the shared registry. It carries the
	// promoted bundle id + owner so EVERY node re-hydrates that bundle's
	// constructs into its own shared registry within seconds -- making a
	// promote on node A callable on node B with no restart. Like
	// cache.invalidate.*, ONLY the authoring-promote subscriber consumes it,
	// so a single broadcast routing rule forwards it everywhere with zero
	// side effects (no automations).
	KindAuthoringPromote

	// KindAuthoringDemote is emitted on the dedicated authoring-demote broadcast
	// channel (memql#2163) when a durably-promoted plain construct is removed
	// (demoted) from the shared registry. The inverse of KindAuthoringPromote: it
	// carries the demoted bundle id + owner so EVERY node REMOVES that bundle's
	// constructs from its own shared registry within seconds -- making a demote on
	// node A take effect on node B with no restart. Like cache.invalidate.* /
	// authoring.promote.*, ONLY the authoring-demote subscriber consumes it, so a
	// single broadcast routing rule forwards it everywhere with zero side effects
	// (no automations).
	KindAuthoringDemote

	// KindProvidersReload is emitted on the dedicated providers-reload
	// broadcast channel (epic memql#4440) when an operator applies a provider
	// configuration change. Provider auth resolves once per process at boot,
	// so a key seeded into the graph is invisible to every running node until
	// something tells them to look again -- and the portal's Apply reaches
	// exactly one replica. It carries only a request id; each node re-reads
	// the shared graph itself. Like cache.invalidate.* / authoring.promote.*,
	// ONLY the providers-reload subscriber consumes it, so a single broadcast
	// routing rule forwards it everywhere with zero side effects (no
	// automations).
	KindProvidersReload

	// These transport kinds are emitted only by the Go automation RunRelay.
	// DSL publish/event steps cannot select them. Receivers require the kind
	// as well as the topic before trusting a mesh peer's authority assertion;
	// arbitrary application events may carry the same topic and payload.
	KindAutomationRunRequest
	KindAutomationRunTrace

	// KindAuthoringArm is emitted on the dedicated authoring-arm broadcast
	// channel (memql#6022, F1) when an authored bundle activates. It carries
	// the bundle id + owner so EVERY replica arms the bundle into its own
	// authored registry and scheduler within seconds -- before it, a bundle
	// was armed only on the node that activated it and reached the others at
	// their next boot. Only the authoring-arm subscriber consumes it, so a
	// single broadcast routing rule forwards it everywhere with zero side
	// effects (no automations).
	//
	// Appended here, after the run-relay kinds, because the mesh carries a
	// kind as its int32 value: inserting it earlier would renumber every kind
	// after it on a node still running the previous build. The subscriber
	// requires this kind as well as the topic, and an authored event step
	// cannot mint it (steps.mapEventKind), so a DSL publish on the topic is
	// not a broadcast.
	KindAuthoringArm

	// KindAuthoringDisarm is the inverse of KindAuthoringArm (memql#6022,
	// F1): emitted when an active authored bundle is retired, so every
	// replica takes the bundle out of its own registry and scheduler. Same
	// single-consumer broadcast shape, same append-only placement.
	KindAuthoringDisarm

	// KindSessionAccountChanged is emitted when a person's sign-in session is
	// switched to another account (account switching, Task 1.6). It names the
	// session, and every node closes that session's open streams
	// (`account_switched`) and drops its cached answer. Same single-consumer
	// broadcast shape and the same append-only placement as the arm kinds
	// above: the mesh carries a kind as its int32 value, and the subscribers
	// require this kind as well as the topic, which an authored event step
	// cannot mint (steps.mapEventKind), so a DSL publish on the topic closes
	// nobody's stream.
	KindSessionAccountChanged
)

// String returns a human-readable name for the event kind.
func (k Kind) String() string {
	switch k {
	case KindTelemetry:
		return "telemetry"
	case KindMessage:
		return "message"
	case KindGraphUpdate:
		return "graph_update"
	case KindAIEvent:
		return "si_event"
	case KindNodeCreated:
		return "node_created"
	case KindNodeDeleted:
		return "node_deleted"
	case KindNodeUpdated:
		return "node_updated"
	case KindQueryExecuted:
		return "query_executed"
	case KindAICompletionStarted:
		return "si_completion_started"
	case KindAICompletionFinished:
		return "si_completion_finished"
	case KindAICompletionError:
		return "si_completion_error"
	case KindSessionOpened:
		return "session_opened"
	case KindSessionClosed:
		return "session_closed"
	case KindAutomationStarted:
		return "automation_started"
	case KindAutomationCompleted:
		return "automation_completed"
	case KindAutomationFailed:
		return "automation_failed"
	case KindAutomationStepStarted:
		return "automation_step_started"
	case KindAutomationStepCompleted:
		return "automation_step_completed"
	case KindAutomationStepFailed:
		return "automation_step_failed"
	case KindToolCalled:
		return "tool_called"
	case KindToolCompleted:
		return "tool_completed"
	case KindToolFailed:
		return "tool_failed"
	case KindClusterNodeRegistered:
		return "cluster_node_registered"
	case KindClusterNodeDeregistered:
		return "cluster_node_deregistered"
	case KindClusterNodeHealthChanged:
		return "cluster_node_health_changed"
	case KindSpawnRequested:
		return "spawn_requested"
	case KindSpawnCompleted:
		return "spawn_completed"
	case KindSpawnFailed:
		return "spawn_failed"
	case KindCacheInvalidate:
		return "cache_invalidate"
	case KindPreconditionMissed:
		return "precondition_missed"
	case KindProvidersReload:
		return "providers_reload"
	case KindAutomationRunRequest:
		return "automation_run_request"
	case KindAutomationRunTrace:
		return "automation_run_trace"
	case KindAuthoringPromote:
		return "authoring_promote"
	case KindAuthoringDemote:
		return "authoring_demote"
	case KindAuthoringArm:
		return "authoring_arm"
	case KindAuthoringDisarm:
		return "authoring_disarm"
	case KindSessionAccountChanged:
		return "session_account_changed"
	default:
		return "unspecified"
	}
}

// Topic constants for common event topics.
const (
	// Graph node events
	// TopicGraphNode is the base of the graph.node.<action>.<concept> CDC
	// grammar; the per-action topics below append the action segment. The
	// structured-subscribe composer (GraphSubscriptionPatterns) uses this
	// base + a "*" action wildcard for "all actions".
	TopicGraphNode        = "graph.node"
	TopicGraphNodeCreated = "graph.node.created"
	TopicGraphNodeDeleted = "graph.node.deleted"
	TopicGraphNodeUpdated = "graph.node.updated"

	// Cache invalidation events (epic 5, issue 5.6 / memql#1970). A
	// dedicated broadcast channel: every graph write also emits
	// cache.invalidate.<concept> here, ONLY the result-cache evictor
	// subscribes to it, and a single broadcast routing rule forwards it
	// to every node. Decoupling cache eviction from per-concept
	// graph-write forwarding removes the automation-double-fire risk
	// 5.5's per-concept graph forwarding would have carried.
	TopicCacheInvalidate = "cache.invalidate"

	// Query events
	TopicQueryExecuted = "query.executed"

	// AI events
	TopicAICompletionStarted  = "ai.completion.started"
	TopicAICompletionFinished = "ai.completion.finished"
	TopicAICompletionError    = "ai.completion.error"

	// Session events
	TopicSessionOpened = "session.opened"
	TopicSessionClosed = "session.closed"

	// Automation events
	TopicAutomationStarted       = "automation.started"
	TopicAutomationCompleted     = "automation.completed"
	TopicAutomationFailed        = "automation.failed"
	TopicAutomationStepStarted   = "automation.step.started"
	TopicAutomationStepCompleted = "automation.step.completed"
	TopicAutomationStepFailed    = "automation.step.failed"

	// Self-healing precondition events (Epic 4 / memql#2139). When a
	// first-class automation precondition evaluates false at the start
	// of a run, the harness emits TopicPreconditionMissed -- the clean
	// repair trigger the LLM repair loop (E4.4) subscribes to AND the
	// cross-machine portability signal. This is its OWN topic, NOT under
	// automation.# -- the mesh blocks automation.# from cross-node
	// forwarding (component/node/routing.go), so a precondition miss on
	// one replica would be invisible to a repair loop on another. A
	// dedicated topic + a healing.* forward routing rule makes the miss
	// signal mesh-consistent (multi-node is the default).
	TopicPreconditionMissed = "healing.precondition.missed"

	// Authoring-promote broadcast (issue znasllc-io/memql-cockpit#232). A
	// dedicated channel: a durable promote emits authoring.promote.<bundleId>
	// here, ONLY the authoring-promote subscriber consumes it, and a single
	// broadcast routing rule (authoring.promote.*) forwards it to every node
	// so a promote on one node re-hydrates the bundle's constructs into every
	// node's shared registry within seconds (no restart). Modeled on
	// cache.invalidate.* (memql#1970): a single-consumer broadcast topic with
	// zero automation side effects.
	TopicAuthoringPromote = "authoring.promote"

	// Authoring-demote broadcast (memql#2163). The inverse of
	// authoring.promote: a durable DEMOTE emits authoring.demote.<bundleId> on
	// this separate channel, ONLY the authoring-demote subscriber consumes it,
	// and a single broadcast routing rule (authoring.demote.*) forwards it to
	// every node so a demote on one node REMOVES the construct(s) from every
	// node's shared registry within seconds (no restart). Single-consumer
	// broadcast topic with zero automation side effects, like authoring.promote.
	TopicAuthoringDemote = "authoring.demote"

	// Authoring-arm broadcast (memql#6022, F1). Activating an authored bundle
	// emits authoring.arm.<bundleId> on this channel, ONLY the authoring-arm
	// subscriber consumes it, and a single broadcast routing rule
	// (authoring.arm.*) forwards it to every node, so every replica arms the
	// bundle into its own authored registry and scheduler within seconds (no
	// restart). Distinct from authoring.promote, which re-hydrates PLAIN
	// constructs into the shared registry: arming registers owner-scoped
	// constructs, automations among them, into each node's authored runtime.
	TopicAuthoringArm = "authoring.arm"

	// Authoring-disarm broadcast (memql#6022, F1). The inverse of
	// authoring.arm: retiring an active authored bundle emits
	// authoring.disarm.<bundleId>, and a single broadcast routing rule
	// (authoring.disarm.*) forwards it to every node, so every replica takes
	// the bundle's constructs out of its own authored runtime.
	TopicAuthoringDisarm = "authoring.disarm"

	// Providers-reload broadcast (epic memql#4440). A dedicated channel: the
	// owner-gated `providersReload` builtin emits
	// providers.reload.<requestId> here, ONLY the providers-reload subscriber
	// consumes it, and a single broadcast routing rule (providers.reload.*)
	// forwards it to every node so a credential seeded through the portal
	// takes effect fleet-wide within seconds, with no restart. Same
	// single-consumer broadcast shape as cache.invalidate.* /
	// authoring.promote.*, and the same zero automation side effects.
	TopicProvidersReload = "providers.reload"

	// Session-account broadcast (account switching, Task 1.6). A switch emits
	// sessionaccount.changed.<sessionId>; a single broadcast routing rule
	// (component/node/routing_session_account.go) forwards it to every node.
	//
	// NOT UNDER "session.": defaultRoutingRules BLOCKS "session.#" (the stream
	// open/close chatter stays node-local), and a block rule beats a forward
	// rule, so a topic under that prefix would die on the node that published
	// it with every unit test still green.
	TopicSessionAccountChanged = "sessionaccount.changed"

	// UTCP Tool events
	TopicToolCalled    = "tool.called"
	TopicToolCompleted = "tool.completed"
	TopicToolFailed    = "tool.failed"

	// Cluster node events
	TopicClusterNodeRegistered    = "cluster.node.registered"
	TopicClusterNodeDeregistered  = "cluster.node.deregistered"
	TopicClusterNodeHealthChanged = "cluster.node.health_changed"

	// Spawn events
	TopicSpawnRequested = "cluster.spawn.requested"
	TopicSpawnCompleted = "cluster.spawn.completed"
	TopicSpawnFailed    = "cluster.spawn.failed"

	// System lifecycle events
	TopicSystemStartup  = "system.startup"
	TopicSystemShutdown = "system.shutdown"
)

// Event represents an event that can be published to the event bus.
type Event struct {
	// Topic is the hierarchical topic string (e.g., "graph.node.created.Skills").
	Topic string

	// Kind is the type of event.
	Kind Kind

	// Timestamp is when the event occurred.
	Timestamp time.Time

	// Payload contains event-specific data.
	Payload map[string]any

	// Metadata contains additional context (e.g., actor).
	Metadata map[string]string

	// OriginNodeId is the ID of the node where this event was originally
	// published. Empty string means the event originated locally.
	// Set by the distributed EventBridge when forwarding events from peers.
	OriginNodeId string

	// Partition is the data isolation boundary this event belongs to.
	Partition string

	// Cause is the event's causal lineage -- the automation run that
	// published it, the chain of runs it belongs to, and how deep that chain
	// is (component/events/cause.go, epic memql#5380). The zero value means a
	// root event: nothing published it. Set via WithCause; carried across the
	// mesh hop on typed fields of EventForward and EventPublish, never reset
	// to zero at a node boundary.
	Cause Cause
}

// NewEvent creates a new event with the current timestamp.
func NewEvent(topic string, kind Kind, payload map[string]any) Event {
	return Event{
		Topic:     topic,
		Kind:      kind,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
		Metadata:  make(map[string]string),
	}
}

// WithMetadata returns a copy of the event with additional metadata.
func (e Event) WithMetadata(key, value string) Event {
	if e.Metadata == nil {
		e.Metadata = make(map[string]string)
	}
	e.Metadata[key] = value
	return e
}

// IsRemote returns true if this event was forwarded from another node.
func (e Event) IsRemote() bool {
	return e.OriginNodeId != ""
}

// PayloadOmittedFieldsKey is the payload key that marks a thinned row event: a
// graph event too large to broadcast whole, whose largest fields stayed behind
// on the node that wrote the row (component/node, meshMaxEventBytes). It lists
// the fields left out. Only that node's bridge sets it, on the copy it puts on
// the mesh, so the writer's own subscribers never see it.
const PayloadOmittedFieldsKey = "payloadOmittedFields"

// PayloadThinned reports whether this event is a thinned copy of a row event.
//
// A thinned copy is true about the fields it carries and silent about the rest,
// so a reader of it must not treat an absent field as an empty one. The row
// itself is whole, and a read of it answers the missing fields.
func (e Event) PayloadThinned() bool {
	_, thinned := e.Payload[PayloadOmittedFieldsKey]
	return thinned
}

// Clone returns a deep copy of the event.
// WithPartition returns a copy of the event with the partition set.
func (e Event) WithPartition(partition string) Event {
	e.Partition = partition
	return e
}

func (e Event) Clone() Event {
	clone := Event{
		Topic:        e.Topic,
		Kind:         e.Kind,
		Timestamp:    e.Timestamp,
		OriginNodeId: e.OriginNodeId,
		Partition:    e.Partition,
		Cause:        e.Cause.Clone(),
	}

	if e.Payload != nil {
		clone.Payload = make(map[string]any, len(e.Payload))
		for k, v := range e.Payload {
			clone.Payload[k] = v
		}
	}

	if e.Metadata != nil {
		clone.Metadata = make(map[string]string, len(e.Metadata))
		for k, v := range e.Metadata {
			clone.Metadata[k] = v
		}
	}

	return clone
}
