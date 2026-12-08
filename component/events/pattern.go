package events

import (
	"path"
	"strings"
)

// Match checks if a topic matches a glob pattern.
//
// Patterns support two wildcards:
//   - "*" matches exactly one segment (e.g., "graph.node.*" matches "graph.node.created")
//   - "#" matches zero or more segments (e.g., "graph.#" matches "graph.node.created.Skills")
//
// Wildcards can also appear within a segment for intra-segment matching:
//   - "v1:cognition:*" matches "v1:cognition:utterance" (glob within a dot-segment)
//   - "prefix*" matches "prefixSuffix"
//
// Examples:
//   - Match("graph.node.*", "graph.node.created") → true
//   - Match("graph.node.*", "graph.node.created.Skills") → false
//   - Match("graph.#", "graph.node.created.Skills") → true
//   - Match("graph.node.created", "graph.node.created") → true
//   - Match("*", "graph") → true
//   - Match("#", "graph.node.created") → true
//   - Match("graph.node.created.v1:cognition:*", "graph.node.created.v1:cognition:utterance") → true
func Match(pattern, topic string) bool {
	// "#" matches everything including empty
	if pattern == "#" {
		return true
	}

	if pattern == "" || topic == "" {
		return pattern == topic
	}

	// Exact match shortcut
	if pattern == topic {
		return true
	}

	patternParts := strings.Split(pattern, ".")
	topicParts := strings.Split(topic, ".")

	return matchParts(patternParts, topicParts)
}

// matchParts recursively matches pattern parts against topic parts.
func matchParts(pattern, topic []string) bool {
	pi, ti := 0, 0

	for pi < len(pattern) {
		if pi >= len(pattern) {
			return ti >= len(topic)
		}

		part := pattern[pi]

		switch part {
		case "#":
			// "#" at the end matches everything remaining
			if pi == len(pattern)-1 {
				return true
			}

			// Try matching "#" against 0, 1, 2, ... segments
			for skip := 0; skip <= len(topic)-ti; skip++ {
				if matchParts(pattern[pi+1:], topic[ti+skip:]) {
					return true
				}
			}
			return false

		case "*":
			// "*" must match exactly one segment
			if ti >= len(topic) {
				return false
			}
			pi++
			ti++

		default:
			// Literal or intra-segment glob match
			if ti >= len(topic) {
				return false
			}
			if strings.ContainsAny(part, "*?") {
				// Support glob wildcards within a segment (e.g., "v1:cognition:*" matches "v1:cognition:utterance")
				matched, err := path.Match(part, topic[ti])
				if err != nil || !matched {
					return false
				}
			} else if topic[ti] != part {
				return false
			}
			pi++
			ti++
		}
	}

	// Pattern exhausted, topic must also be exhausted
	return ti >= len(topic)
}

// NormalizePattern ensures a pattern is valid and normalized.
// Returns the normalized pattern or the original if already valid.
func NormalizePattern(pattern string) string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "#" // Empty pattern matches everything
	}

	// Remove consecutive dots
	for strings.Contains(pattern, "..") {
		pattern = strings.ReplaceAll(pattern, "..", ".")
	}

	// Trim leading/trailing dots
	pattern = strings.Trim(pattern, ".")

	if pattern == "" {
		return "#"
	}

	return pattern
}

// GraphSubscriptionPatterns composes the bus topic pattern(s) for a
// STRUCTURED graph subscription (memql#2460). The client sends a concept
// TYPE id + a set of CDC action verbs; the server composes the topic so
// the `graph.node.<action>.<concept>` grammar never appears on the client
// wire.
//
//   - concept == ""  -> "#" (all concepts). A concept id carries no dots,
//     so the whole trailing remainder is one logical segment.
//   - len(actions) == 0 -> a single "graph.node.*.<concept>" pattern
//     ("*" matches exactly the one action segment).
//   - otherwise -> one "graph.node.<verb>.<concept>" pattern per verb
//     (created/updated/deleted are disjoint, so the N patterns never
//     double-match a single topic).
//
// The result is fed straight to bus Subscribe + Match; it is the
// server-side equivalent of the retired client filter
// "node.<action>.<concept>" that TopicPatternFromSubscriptionKind used to
// prefix with "graph.".
func GraphSubscriptionPatterns(concept string, actions []string) []string {
	conceptSeg := strings.TrimSpace(concept)
	if conceptSeg == "" {
		conceptSeg = "#"
	}
	if len(actions) == 0 {
		return []string{TopicGraphNode + ".*." + conceptSeg}
	}
	patterns := make([]string, 0, len(actions))
	for _, action := range actions {
		patterns = append(patterns, TopicGraphNode+"."+action+"."+conceptSeg)
	}
	return patterns
}

// BuildTopicWithConcept creates a topic string with an optional concept suffix.
// Format: baseTopic.{concept}
// Example: "graph.node.created.v1:cognition:participant"
func BuildTopicWithConcept(baseTopic, concept string) string {
	concept = strings.TrimSpace(concept)
	if concept == "" {
		return baseTopic
	}
	return baseTopic + "." + concept
}

// TopicNodeCreated returns the CDC topic for node creation events for the given concept.
// Example: TopicNodeCreated("v1:cognition:agent") returns "graph.node.created.v1:cognition:agent".
func TopicNodeCreated(conceptId string) string {
	return BuildTopicWithConcept(TopicGraphNodeCreated, conceptId)
}

// TopicNodeUpdated returns the CDC topic for node update events for the given concept.
func TopicNodeUpdated(conceptId string) string {
	return BuildTopicWithConcept(TopicGraphNodeUpdated, conceptId)
}

// TopicNodeDeleted returns the CDC topic for node deletion events for the given concept.
func TopicNodeDeleted(conceptId string) string {
	return BuildTopicWithConcept(TopicGraphNodeDeleted, conceptId)
}

// ConceptFromGraphNodeTopic extracts the concept id from a
// graph.node.{created,updated,deleted}.{conceptId} topic, the inverse
// of BuildTopicWithConcept for the graph-node CDC topics. Returns the
// concept id (e.g. "v1:cognition:utterance") and true on a match;
// returns "" and false for any topic that is not a graph-node CDC
// topic or carries no concept suffix. The concept id itself contains
// dot-free colon segments, so it is the entire remainder after the
// "graph.node.<action>." prefix.
func ConceptFromGraphNodeTopic(topic string) (string, bool) {
	for _, base := range []string{TopicGraphNodeCreated, TopicGraphNodeUpdated, TopicGraphNodeDeleted} {
		prefix := base + "."
		if strings.HasPrefix(topic, prefix) {
			concept := strings.TrimSpace(topic[len(prefix):])
			if concept == "" {
				return "", false
			}
			return concept, true
		}
	}
	return "", false
}

// TopicCacheInvalidateForConcept returns the dedicated cache-invalidation
// topic for the given concept (epic 5, issue 5.6 / memql#1970).
// Example: TopicCacheInvalidateForConcept("v1:cognition:utterance")
// returns "cache.invalidate.v1:cognition:utterance". This is the
// separate broadcast channel ONLY the result-cache evictor subscribes
// to; a single `cache.invalidate.*` routing rule forwards it to every
// node, so eviction propagates cross-node with no per-concept graph
// forwarding (which would risk firing automations on sibling replicas).
func TopicCacheInvalidateForConcept(conceptId string) string {
	return BuildTopicWithConcept(TopicCacheInvalidate, conceptId)
}

// ConceptFromCacheInvalidateTopic extracts the concept id from a
// cache.invalidate.{conceptId} topic, the inverse of
// TopicCacheInvalidateForConcept. Returns the concept id and true on a
// match; "" and false otherwise. The concept id is the entire remainder
// after the "cache.invalidate." prefix (it carries colon segments, no
// further dots).
func ConceptFromCacheInvalidateTopic(topic string) (string, bool) {
	prefix := TopicCacheInvalidate + "."
	if !strings.HasPrefix(topic, prefix) {
		return "", false
	}
	concept := strings.TrimSpace(topic[len(prefix):])
	if concept == "" {
		return "", false
	}
	return concept, true
}

// TopicAuthoringPromoteForBundle returns the dedicated authoring-promote topic
// for the given bundle id (issue znasllc-io/memql-cockpit#232). Example:
// TopicAuthoringPromoteForBundle("utcp-promote-abc") returns
// "authoring.promote.utcp-promote-abc". This is the separate broadcast channel
// ONLY the authoring-promote subscriber consumes; a single
// `authoring.promote.*` routing rule forwards it to every node, so a durable
// promote re-hydrates the bundle on every replica with no per-construct routing
// rule. Bundle ids carry hyphen + short-id segments, not dots, so the whole
// remainder after the prefix is the bundle id.
func TopicAuthoringPromoteForBundle(bundleId string) string {
	return BuildTopicWithConcept(TopicAuthoringPromote, bundleId)
}

// BundleFromAuthoringPromoteTopic extracts the bundle id from an
// authoring.promote.{bundleId} topic, the inverse of
// TopicAuthoringPromoteForBundle. Returns the bundle id and true on a match; ""
// and false otherwise.
func BundleFromAuthoringPromoteTopic(topic string) (string, bool) {
	prefix := TopicAuthoringPromote + "."
	if !strings.HasPrefix(topic, prefix) {
		return "", false
	}
	bundleId := strings.TrimSpace(topic[len(prefix):])
	if bundleId == "" {
		return "", false
	}
	return bundleId, true
}

// TopicAuthoringDemoteForBundle returns the dedicated authoring-demote topic for
// the given bundle id (memql#2163), the inverse of
// TopicAuthoringPromoteForBundle: a durable DEMOTE emits
// authoring.demote.<bundleId> on a separate broadcast channel ONLY the
// authoring-demote subscriber consumes; a single `authoring.demote.*` routing
// rule forwards it to every node, so a demote on one node REMOVES the
// construct(s) from every replica's shared registry with no restart and no
// per-construct routing rule. Bundle ids carry hyphen + short-id segments, not
// dots, so the whole remainder after the prefix is the bundle id.
func TopicAuthoringDemoteForBundle(bundleId string) string {
	return BuildTopicWithConcept(TopicAuthoringDemote, bundleId)
}

// BundleFromAuthoringDemoteTopic extracts the bundle id from an
// authoring.demote.{bundleId} topic, the inverse of
// TopicAuthoringDemoteForBundle. Returns the bundle id and true on a match; ""
// and false otherwise.
func BundleFromAuthoringDemoteTopic(topic string) (string, bool) {
	prefix := TopicAuthoringDemote + "."
	if !strings.HasPrefix(topic, prefix) {
		return "", false
	}
	bundleId := strings.TrimSpace(topic[len(prefix):])
	if bundleId == "" {
		return "", false
	}
	return bundleId, true
}

// TopicAuthoringArmForBundle returns the dedicated authoring-arm topic for the
// given bundle id (memql#6022, F1). Example:
// TopicAuthoringArmForBundle("emr0a1b") returns "authoring.arm.emr0a1b".
// Activating a bundle emits it on a broadcast channel ONLY the authoring-arm
// subscriber consumes; a single `authoring.arm.*` routing rule forwards it to
// every node, so every replica arms the bundle with no restart. Bundle ids
// carry colon, hyphen and hex segments, never dots, so the whole remainder
// after the prefix is the bundle id.
func TopicAuthoringArmForBundle(bundleId string) string {
	return BuildTopicWithConcept(TopicAuthoringArm, bundleId)
}

// BundleFromAuthoringArmTopic extracts the bundle id from an
// authoring.arm.{bundleId} topic, the inverse of TopicAuthoringArmForBundle.
// Returns the bundle id and true on a match; "" and false otherwise.
func BundleFromAuthoringArmTopic(topic string) (string, bool) {
	return bundleFromTopic(TopicAuthoringArm, topic)
}

// TopicAuthoringDisarmForBundle returns the dedicated authoring-disarm topic for
// the given bundle id (memql#6022, F1), the inverse of
// TopicAuthoringArmForBundle: retiring an active bundle emits
// authoring.disarm.<bundleId>, and a single `authoring.disarm.*` routing rule
// forwards it to every node, so every replica disarms the bundle.
func TopicAuthoringDisarmForBundle(bundleId string) string {
	return BuildTopicWithConcept(TopicAuthoringDisarm, bundleId)
}

// BundleFromAuthoringDisarmTopic extracts the bundle id from an
// authoring.disarm.{bundleId} topic, the inverse of
// TopicAuthoringDisarmForBundle. Returns the bundle id and true on a match; ""
// and false otherwise.
func BundleFromAuthoringDisarmTopic(topic string) (string, bool) {
	return bundleFromTopic(TopicAuthoringDisarm, topic)
}

// bundleFromTopic is the shared inverse of the per-bundle broadcast topics: the
// non-empty remainder after base + ".".
func bundleFromTopic(base, topic string) (string, bool) {
	prefix := base + "."
	if !strings.HasPrefix(topic, prefix) {
		return "", false
	}
	bundleId := strings.TrimSpace(topic[len(prefix):])
	if bundleId == "" {
		return "", false
	}
	return bundleId, true
}

// TopicProvidersReloadFor returns the dedicated providers-reload topic for one
// Apply (epic memql#4440). TopicProvidersReloadFor("r-7f3a") returns
// "providers.reload.r-7f3a".
//
// The request id is a topic SEGMENT rather than payload-only so two Applies in
// quick succession are two distinct topics -- which is what stops a bus from
// treating them as one, and what lets each node's log line be tied back to the
// click that caused it.
func TopicProvidersReloadFor(requestId string) string {
	return BuildTopicWithConcept(TopicProvidersReload, requestId)
}

// TopicSessionAccountChangedFor returns the broadcast topic announcing that the
// sign-in session sessionId (bare id) now acts in another account. The session
// id is a topic SEGMENT so two switches in quick succession are two topics.
func TopicSessionAccountChangedFor(sessionId string) string {
	return BuildTopicWithConcept(TopicSessionAccountChanged, sessionId)
}
