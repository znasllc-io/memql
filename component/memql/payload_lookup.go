package memql

// payloadLookup is one lookup: the ids of concepts that carry one value of a
// payload field on some version. It is read in one of two places
// (lookupPlace, latest_scan_lookup.go):
//
//   - the partial index it names (component/database's payload_lookup_index.go:
//     ((payload->>'<field>'), concept, id, "createdAt" DESC), partial on
//     concepts), which every old migration builds and which two lookups keep
//     for good, the work journal and the sign-in session, because readers
//     outside the engine need their answer exact;
//   - for the other 27, the lookup table, one key per concept
//     (memorynodes.LookupKeys), once the cluster's switch is on. The lookup job
//     drops their indexes a minute later
//     (component/database/memory-nodes/lookup_table.go).
//
// A NEW LOOKUP IS A KEY OF THE LOOKUP TABLE, NEVER A NEW INDEX ON
// "MemoryNodes": TestMemoryNodesCarriesOnlyTheReviewedIndexes fails the build
// on one, because every index is copied to every chunk and planned by every
// read. Add the entry here with an index name nothing builds, and its key.
type payloadLookup struct {
	index    string
	field    string
	concepts []string
	// partial narrows the index further, to the versions on which each of
	// these payload fields equals its value, so it holds a small slice of a
	// large concept: one version per succeeded run rather than every version
	// of every run. Such a lookup serves a read only when the read REQUIRES
	// every one of these equalities. Otherwise the read could return a row
	// the index does not hold, and the planner could not use the index
	// anyway, because the query would not imply its predicate.
	partial []payloadEquality
	// coarse marks a field one value of which can cover most of the concept.
	// The run owner is the case: whoever owns the pipelines owns every
	// pipeline run, and every step boundary writes the run again, so that
	// owner's range is the run history (production, 2026-10-29). A coarse
	// lookup starts a read only when no finer one serves it, and is never
	// ANDed beside one: latestLookupKeys says why. A newest-first feed it
	// decides is walked to its page instead, where a walk index serves the
	// field (payloadWalks, latestScanWalk).
	coarse bool
}

// payloadEquality is one payload field equal to one set string.
type payloadEquality struct {
	field, value string
}

// payloadLookups is every lookup. The executor never reads the catalog to learn
// them -- it trusts this list, as it trusts the latest-row index -- so
// TestPayloadLookupsAreTheMigratedLookupIndexes holds the list to the indexes
// the migrations build, in both directions, TestEveryLookupIsAnIndexOrKeysForEachConcept
// holds it to the lookup table's keys, and TestLookupsReadTheTableOnceTheSwitchIsOn
// reads every key both ways.
var payloadLookups = []payloadLookup{
	{index: "memory_nodes_library_folder_lookup_idx", field: "folderId", concepts: []string{"v1:library:artifact"}},
	{index: "memory_nodes_library_run_lookup_idx", field: "producedByRunId", concepts: []string{"v1:library:artifact"}},
	{index: "memory_nodes_email_provider_lookup_idx", field: "providerMessageId", concepts: []string{"v1:email:sendOperation"}},
	{index: "memory_nodes_work_journal_lookup_idx", field: "runId", concepts: []string{"v1:work:step", "v1:work:approval", "v1:work:modelCall", "v1:work:observation"}},
	{index: "memory_nodes_work_run_owner_lookup_idx", field: "ownerUserId", concepts: []string{"v1:work:run"}, coarse: true},
	{index: "memory_nodes_work_run_goal_lookup_idx", field: "goalId", concepts: []string{"v1:work:run"}},
	// The procedure corpus (workRunsForOwnerGoalSignature) reads one goal
	// signature's SUCCEEDED runs; partial on that status, so a run finished
	// once is one entry, not one per step boundary.
	{index: "memory_nodes_work_run_signature_lookup_idx", field: "goalSignature", concepts: []string{"v1:work:run"},
		partial: []payloadEquality{{"status", "succeeded"}}},
	// The Library's revision reads (workDocumentRevisionRequest and its two
	// siblings) name this one automation. A lookup over every automation
	// would let a common one -- a pipeline's -- drive a read with the history
	// of every owner, so the index holds only this one's runs.
	{index: "memory_nodes_work_run_revision_lookup_idx", field: "automationName", concepts: []string{"v1:work:run"},
		partial: []payloadEquality{{"automationName", "reviseLibraryDocument"}}},
	// authSessionByTokenHash. It was the revocation check, run for every
	// verified HTTP request and stream open; that check now reads the session
	// by its id (authSessionByIdSystem), because the row holds the hash of a
	// session's FIRST token only and the lookup found nothing for any later
	// one. What still reads by this field is identity's logout, which revokes
	// by the first-party cookie. A digest names one session, so its range is
	// that session's versions, however many sessions the cluster has.
	{index: "memory_nodes_auth_session_hash_lookup_idx", field: "tokenHash", concepts: []string{"v1:identity:authSession"}},
	{index: "memory_nodes_recipient_digest_lookup_idx", field: "emailDigest", concepts: []string{"v1:campaigns:recipient"}},
	{index: "memory_nodes_consent_digest_lookup_idx", field: "emailDigest", concepts: []string{"v1:campaigns:consentEvent"}},
	// The access surface's two credential lookups and "last opened"
	// (deployable access codes). A digest names one row, so these are the reads
	// a visitor's request makes first, and they must not cost the concept.
	{index: "memory_nodes_access_tokenhash_lookup_idx", field: "tokenHash", concepts: []string{"v1:platform:siteAccessSession"}},
	{index: "memory_nodes_access_codeid_lookup_idx", field: "codeId", concepts: []string{"v1:platform:siteAccessSession"}},
	{index: "memory_nodes_access_codehash_lookup_idx", field: "codeHash", concepts: []string{"v1:platform:siteAccessCode"}},
	// The calls capability's digest lookups (a key, a pass, a host or guest link).
	// A secret's digest names one row, so each is one range read.
	{index: "memory_nodes_calls_history_key_lookup_idx", field: "keyId", concepts: []string{"v1:calls:history", "v1:calls:seat"}},
	{index: "memory_nodes_calls_seat_credential_lookup_idx", field: "credentialId", concepts: []string{"v1:calls:seat"}},
	{index: "memory_nodes_calls_credential_digest_lookup_idx", field: "credentialDigest", concepts: []string{"v1:calls:credential"}},
	{index: "memory_nodes_calls_simulation_key_lookup_idx", field: "keyId", concepts: []string{"v1:calls:simulatedWalletEntry"}},
	{index: "memory_nodes_calls_funding_pass_lookup_idx", field: "fundingPassId", concepts: []string{"v1:calls:room"}},
	{index: "memory_nodes_calls_credential_key_lookup_idx", field: "keyId", concepts: []string{"v1:calls:credential"}},
	{index: "memory_nodes_calls_key_digest_lookup_idx", field: "digest", concepts: []string{"v1:calls:key"}},
	// Only the shared table's key 33 is built; no new MemoryNodes index is allowed.
	{index: "memory_nodes_calls_private_room_code_digest_lookup_idx", field: "codeDigest", concepts: []string{"v1:calls:privateRoom"}},
	{index: "memory_nodes_calls_phone_record_key_lookup_idx", field: "keyId", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_phone_record_external_id_lookup_idx", field: "externalId", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_phone_record_address_lookup_idx", field: "address", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_phone_record_room_lookup_idx", field: "roomId", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_phone_record_operation_lookup_idx", field: "operationId", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_phone_record_work_pending_lookup_idx", field: "workPending", concepts: []string{"v1:calls:phoneRecord"}},
	{index: "memory_nodes_calls_session_digest_lookup_idx", field: "tokenDigest", concepts: []string{"v1:calls:session"}},
	{index: "memory_nodes_calls_guest_digest_lookup_idx", field: "guestDigest", concepts: []string{"v1:calls:room", "v1:calls:scheduledCall"}},
	{index: "memory_nodes_calls_host_digest_lookup_idx", field: "hostDigest", concepts: []string{"v1:calls:room", "v1:calls:scheduledCall"}},
	// The join and queue paths' per-parent reads, every request: the seats and queue entries of
	// one room, and the rooms and scheduled calls of one key.
	{index: "memory_nodes_calls_room_lookup_idx", field: "roomId", concepts: []string{"v1:calls:seat", "v1:calls:queueEntry"}},
	{index: "memory_nodes_calls_key_lookup_idx", field: "keyId", concepts: []string{"v1:calls:room", "v1:calls:scheduledCall"}},
	// The capacity read every join, start and queue poll makes: the open rooms of one
	// media server, whose seats every call on it shares. It requires an open room, so
	// it is served by the index of the versions written while a room was open, listed
	// first so payloadLookupFor finds it before the index of every version below: with
	// v1:calls:room keeping only its newest version past a day, an ended room leaves
	// this one, and the read costs the server's open rooms and the rooms open on it
	// within the last day rather than its whole history.
	{index: "memory_nodes_calls_open_room_lookup_idx", field: "mediaServerId", concepts: []string{"v1:calls:room"},
		partial: []payloadEquality{{"status", "open"}}},
	// Every version of every room placed on a media server (migration 20261118120000),
	// kept because a migration on main is never edited. A read of a server's rooms that
	// does not require them open starts here.
	{index: "memory_nodes_calls_media_server_lookup_idx", field: "mediaServerId", concepts: []string{"v1:calls:room"}},
	// The datasync retry pass (inboundRequestsDueForRetry, every minute) and
	// the given-up list read the FAILED deliveries; partial on that status, so
	// the range is the deliveries that ever failed and never the inbox, whose
	// every row carries its body.
	{index: "memory_nodes_inbound_failed_lookup_idx", field: "status", concepts: []string{"v1:platform:inboundRequest"},
		partial: []payloadEquality{{"status", "failed"}}},
}

// payloadLookupFor returns the lookup index serving term on concept for a read
// whose filter requires terms, if one does.
func payloadLookupFor(concept string, term payloadLookupTerm, terms []payloadLookupTerm) (payloadLookup, bool) {
	for _, lookup := range payloadLookups {
		if lookup.field != term.field || !servesConcept(lookup.concepts, concept) {
			continue
		}
		if requiresEqualities(terms, lookup.partial) {
			return lookup, true
		}
	}
	return payloadLookup{}, false
}

// payloadWalk is one newest-first walk index (component/database's
// payload_walk_index.go): ((payload->>'<field>'), concept, "createdAt" DESC,
// id), partial on concepts. Its range for one value of field is every version
// carrying the value, newest first, in exactly the order the engine pages
// (createdAt DESC, id ASC) -- the read latestScanWalk makes.
type payloadWalk struct {
	index    string
	field    string
	concepts []string
}

// payloadWalks is every walk index the migrations build, held to the catalog
// in both directions by TestPayloadWalksAreTheMigratedWalkIndexes.
var payloadWalks = []payloadWalk{
	{index: "memory_nodes_work_run_owner_walk_idx", field: "ownerUserId", concepts: []string{"v1:work:run"}},
}

// payloadWalkFor reports whether a walk index serves field on concept.
func payloadWalkFor(concept, field string) bool {
	for _, walk := range payloadWalks {
		if walk.field == field && servesConcept(walk.concepts, concept) {
			return true
		}
	}
	return false
}

func servesConcept(concepts []string, concept string) bool {
	for _, served := range concepts {
		if served == concept {
			return true
		}
	}
	return false
}

// requiresEqualities reports whether terms require every one of equalities:
// each one is a term on its field with that single value.
func requiresEqualities(terms []payloadLookupTerm, equalities []payloadEquality) bool {
	for _, equality := range equalities {
		required := false
		for _, term := range terms {
			if term.field == equality.field && len(term.values) == 1 && term.values[0] == equality.value {
				required = true
				break
			}
		}
		if !required {
			return false
		}
	}
	return true
}
