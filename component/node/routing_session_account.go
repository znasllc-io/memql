package node

// routing_session_account.go registers the mesh forwarding rule for the
// session-account announcement (account switching, Task 1.6; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, section 12).
//
// WHY A RULE AT ALL. A person's stream can be open on any bff replica, and
// their browser's other tabs on others; the switch is made through whichever
// replica the front door picked. Event forwarding is DEFAULT-DENY, so without
// this rule the announcement is published, heard on the replica that made the
// switch, and dies there: the session's other streams keep acting in the old
// account until each notices on its own (the two-second backstop in
// component/grpc/session_account_stream.go, which only catches a stream that
// is BUSY). The cluster-e2e and in-process hop tests are written to fail with
// this file removed.
//
// WHY BROADCAST, AND WHY NO BUILD TAG. Streams and a person's HTTP routes are
// served by bff and mcp (and any node type can serve MemqlService.Stream), so
// the target set is open-ended; a rule with a TargetType would leave some node
// type silently stale. The event is tiny, one per switch (a person pressing a
// button), and a node with nothing to close does one map lookup.
//
// WHY THE TOPIC IS NOT UNDER "session.": the block rule "session.#" in
// defaultRoutingRules keeps stream open/close chatter local, and block rules
// evaluate first. The topic constant lives in component/events, not here,
// because the engine publishes it and component/memql must not import this
// package; TestSessionAccountAnnouncementBroadcasts pins that the topic
// reaches this rule.
func init() {
	RegisterRoutingRule(RoutingRule{
		Pattern:    "sessionaccount.changed.*",
		TargetType: "",
	})
}
