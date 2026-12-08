package dslconformance

import (
	"fmt"
	"github.com/znasllc-io/memql/dsl"
	"maps"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	languageAst "github.com/znasllc-io/memql/component/language/ast"
	languageCompiler "github.com/znasllc-io/memql/component/language/compiler"
	"github.com/znasllc-io/memql/component/memql/dslimports"
)

// server_only_parsed_test.go -- memql#2875.
//
// The audit gates used to decide `@serverOnly` by REGEX over source, while the
// LOADER decides by PARSING and sets Function.ServerOnly. Those two can
// disagree, and the disagreement is FAIL-OPEN in the audit: a line beginning
// `@serverOnly` inside a multi-line annotation string, or inside a block
// comment opened on an `@`-line, satisfies the regex -- so the audit EXEMPTS
// the construct from per-row-authz classification and sdk/gen drops it from the
// client surface, while Function.ServerOnly stays false and NOTHING is enforced
// at runtime. #2861 (block comments in the DSL) made that more reachable.
//
// It is not attacker-reachable -- it requires authoring the construct in-repo.
// The reason to close it is that the classification test is the backstop that
// hard-fails on any new unclassified construct, and a construct that can slip
// out of that gate while ALSO having no runtime enforcement is the one shape
// the gate exists to make impossible.
//
// # This reads the PARSED tree, which is what the issue asked for
//
// An earlier attempt argued the audit could not read a parsed verdict from
// package `dsl` because `component/memql` imports `dsl`, so `dsl` cannot import
// back to load a function registry. The registry half of that is true and the
// conclusion was wrong: `component/memql/dslimports` is importable from here
// and ALREADY IS (test/dslconformance/filter_field_coverage_test.go, test/dslconformance/embed_test.go), and
// `dslimports.Load` hands back `Files map[path]*ast.File` -- the parsed AST for
// every file in the tree, in ~0.2s.
//
// The loader's rule is `hasFlagAttribute(def.Attributes, "serverOnly")`
// (component/memql/function_loader.go). serverOnlyConstructs applies exactly
// that rule to exactly the same parse, so "the gate exempted it" and "the
// runtime enforces it" cannot diverge by construction rather than merely
// failing a comparison. That is the difference between this and a parity test.

// serverOnlyKey identifies a construct for audit purposes. Name alone is not
// enough: two domains may declare the same construct name.
type serverOnlyKey struct {
	Path string
	Name string
}

var (
	serverOnlyOnce sync.Once
	serverOnlySet  map[serverOnlyKey]bool
	serverOnlyErr  error
	serverOnlySeen int
)

// serverOnlyConstructs returns the set of constructs carrying a REAL
// `@serverOnly` annotation, derived from the parsed AST rather than from source
// text.
//
// Cached: the parse is ~0.2s and several gates consult it.
func serverOnlyConstructs(t *testing.T) map[serverOnlyKey]bool {
	t.Helper()
	serverOnlyOnce.Do(func() {
		tree, err := dslimports.Load(dsl.Tree())
		if err != nil {
			// A tree that does not load is a different failure than a
			// divergence, and callers should say so rather than reporting an
			// empty @serverOnly set as "nothing is annotated".
			serverOnlyErr = err
			return
		}
		out := map[serverOnlyKey]bool{}
		seen := 0
		for path, file := range tree.Files {
			if file == nil {
				continue
			}
			for _, def := range file.Definitions {
				name, attrs, ok := declNameAndAttributes(def)
				if !ok {
					continue
				}
				seen++
				for _, a := range attrs {
					// Same rule as the loader's hasFlagAttribute: presence of
					// the attribute NAME. An `@serverOnly` inside a string
					// literal or a comment is not an attribute, so it never
					// appears here -- which is the whole point.
					if a != nil && a.Name == "serverOnly" {
						out[serverOnlyKey{Path: path, Name: name}] = true
					}
				}
			}
		}
		serverOnlySet = out
		serverOnlySeen = seen
	})
	if serverOnlyErr != nil {
		t.Fatalf("dslimports.Load: %v -- the tree did not parse, so the @serverOnly set cannot "+
			"be derived. Fix the parse failure; do not read this as 'no construct is annotated'.",
			serverOnlyErr)
	}
	if serverOnlySeen == 0 {
		t.Fatal("walked 0 named declarations -- every gate keyed on this set would then exempt " +
			"nothing and pass vacuously, which is the failure mode that made the previous " +
			"user-scope detector report a meaningless zero (#2799). Check declNameAndAttributes " +
			"against the AST definition types.")
	}
	// A CLONE: four gates now hold this, and one of them writing to it would
	// corrupt the others' verdicts. Cheap -- eleven entries.
	return maps.Clone(serverOnlySet)
}

// declNameAndAttributes pulls the name + annotations off any named top-level
// declaration.
//
// Every Attributes-bearing kind must be listed. The `default: return false` is
// a SILENT DROP -- Go's type switch has no exhaustiveness check -- so
// TestServerOnlyParsedSetCoversEveryAttributedDeclKind walks the real tree and
// fails on any node type carrying an `Attributes` field that this switch does
// not handle. Without it, the first five kinds were missing (ShapeDecl 87,
// SpecDecl 36, PromptDecl 25, ActionDecl 9, CapabilityDecl 8 = 165
// declarations), which is the exact class of hole this file exists to close.
//
// SeedDecl / ToolDecl / ProviderDecl / PolicyDecl are deliberately absent: they
// carry no Attributes field, so there is nothing to read. RuleDecl DOES carry
// one, so it is listed -- TestServerOnlyParsedSetCoversEveryAttributedDeclKind
// fires on any kind that has an Attributes field and no arm here, and its
// silence today only means the tree carries no rule yet.
func declNameAndAttributes(def languageAst.Node) (string, []*languageAst.Attribute, bool) {
	switch d := def.(type) {
	case *languageAst.FunctionDef:
		return d.Name, d.Attributes, true
	case *languageAst.ConceptDecl:
		return d.Name, d.Attributes, true
	case *languageAst.BuiltinDecl:
		return d.Name, d.Attributes, true
	case *languageAst.ShapeDecl:
		return d.Name, d.Attributes, true
	case *languageAst.SpecDecl:
		return d.Name, d.Attributes, true
	case *languageAst.PromptDecl:
		return d.Name, d.Attributes, true
	case *languageAst.ActionDecl:
		return d.Name, d.Attributes, true
	case *languageAst.CapabilityDecl:
		return d.Name, d.Attributes, true
	case *languageAst.RuleDecl:
		return d.Name, d.Attributes, true
	default:
		return "", nil, false
	}
}

// TestServerOnlyParsedSetMatchesTheTree pins the derived set against the tree,
// so a change that empties or inflates it is visible.
func TestServerOnlyParsedSetMatchesTheTree(t *testing.T) {
	set := serverOnlyConstructs(t)
	if len(set) == 0 {
		t.Fatal("the parsed tree reports ZERO @serverOnly constructs. Either the annotation has " +
			"no live users -- in which case check whether the enforcement in " +
			"component/memql/function_validator.go is still exercised by anything -- or the " +
			"attribute name changed, which would silently exempt nothing and gate nothing.")
	}
	want := map[serverOnlyKey]bool{
		// Recurrence candidates precede the window and are internal input to
		// a complete busy result. OS callers render their window via eventsInWindow.
		{Path: "calendar/queries.memql", Name: "calendarBusyCandidates"}: true,
		// A calendar copy belongs to the signed-in user, but only the worker
		// holding the dual-proof link may project a booking or inspect its tombstone.
		{Path: "calendar/mutations.memql", Name: "saveLinkedCalendarEvent"}: true,
		{Path: "calendar/queries.memql", Name: "calendarCopyById"}:          true,
		// Agent admission is a human-reviewed, exact grant/purpose/room revision.
		// A borrowed site-owner actor proves none of that; raw access would forge
		// approval or expose another guest's unreviewed declaration.
		{Path: "calls/queries.memql", Name: "callsAgentAdmissionById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsAgentAdmission"}: true,
		// Portrait reads require current owner/reviewer/admitted-room authority;
		// writes also prove decoded image bounds, immutable digest and quota.
		// Site row ownership alone is not permission to read participant images.
		{Path: "calls/queries.memql", Name: "callsPortraitById"}:    true,
		{Path: "calls/queries.memql", Name: "callsPortraitsForKey"}: true,
		// Cross-site maintenance and occupied reference inventory are internal
		// cleanup authority; actor scoping alone must never expose these wires.
		{Path: "calls/queries.memql", Name: "callsPortraitMaintenanceCandidates"}: true,
		{Path: "calls/queries.memql", Name: "callsPortraitOccupiedSeats"}:         true,
		{Path: "calls/mutations.memql", Name: "saveCallsPortrait"}:                true,
		// The retirement sweep has no requesting guest. It reads cross-session
		// inactivity and commitments under native account/key gates; the owner
		// actor is borrowed only after the retirement policy has been selected.
		{Path: "calls/queries.memql", Name: "callsGuestRetirementCandidates"}: true,
		{Path: "calls/queries.memql", Name: "callsGuestRecentSessions"}:       true,
		{Path: "calls/queries.memql", Name: "callsGuestRecentSeats"}:          true,
		{Path: "calls/queries.memql", Name: "callsGuestActiveSeats"}:          true,
		{Path: "calls/queries.memql", Name: "callsGuestHeldRooms"}:            true,
		{Path: "calls/queries.memql", Name: "callsGuestHeldBookings"}:         true,
		// Only the native processing protocol proves a current seat's explicit
		// consent and the operator's exact leased identity/track/generation. Owner
		// scoping cannot establish that authority, protect its lease secret, or
		// serialize receipt/rate writes across replicas before an ephemeral send.
		{Path: "calls/queries.memql", Name: "callsProcessingById"}:           true,
		{Path: "calls/queries.memql", Name: "callsProcessingRoomCandidates"}: true,
		{Path: "calls/queries.memql", Name: "callsProcessingReceiptById"}:    true,
		{Path: "calls/queries.memql", Name: "callsProcessingRateById"}:       true,
		{Path: "calls/mutations.memql", Name: "saveCallsProcessing"}:         true,
		{Path: "calls/mutations.memql", Name: "saveCallsProcessingReceipt"}:  true,
		{Path: "calls/mutations.memql", Name: "saveCallsProcessingRate"}:     true,
		// Row ownership cannot prove the exact current seat/session/delegation or
		// settle a provider handshake. Only the native guard may read the private
		// session binding and fence pending/active signalling intent transitions;
		// exposing these writes would let a caller erase unresolved admission work.
		{Path: "calls/queries.memql", Name: "callsMediaSignalsById"}:     true,
		{Path: "calls/queries.memql", Name: "callsMediaSessionsForSeat"}: true,
		{Path: "calls/mutations.memql", Name: "saveCallsMediaSignals"}:   true,
		// A borrowed site-owner actor is not the observed subject's consent or
		// a current admitted recipient. Native gates bind exact parties, consent
		// revision, withdrawal and replay order before an ephemeral media send.
		{Path: "calls/queries.memql", Name: "callsObservationById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsObservation"}: true,
		// Application message authorization is an occupying admission and exact
		// sequence, not deployable ownership. These private batches must not leak
		// other participants' credentials, grants, sessions or keyed body receipts;
		// mutations must preserve native replay gates and shared traffic budgets.
		{Path: "calls/queries.memql", Name: "callsMessageReceiptById"}:   true,
		{Path: "calls/queries.memql", Name: "callsMessageReceipts"}:      true,
		{Path: "calls/queries.memql", Name: "callsMessageRateById"}:      true,
		{Path: "calls/queries.memql", Name: "callsMessageKeys"}:          true,
		{Path: "calls/queries.memql", Name: "callsMessageCredentials"}:   true,
		{Path: "calls/queries.memql", Name: "callsMessageDelegations"}:   true,
		{Path: "calls/queries.memql", Name: "callsMessageSessions"}:      true,
		{Path: "calls/mutations.memql", Name: "saveCallsMessageReceipt"}: true,
		{Path: "calls/mutations.memql", Name: "saveCallsMessageRate"}:    true,

		// A deployable owner is not a report recipient or private reviewer. Native
		// authority binds current admission, immutable expiry, exact revisions,
		// submission budgets and audited operator access before disclosure.
		{Path: "calls/queries.memql", Name: "callsReportById"}:          true,
		{Path: "calls/queries.memql", Name: "callsReportsForRecipient"}: true,
		// Private moderated questions: native admission/visibility gates, no generic work-tool exposure.
		{Path: "calls/queries.memql", Name: "callsQuestionInventory"}: true,
		{Path: "calls/queries.memql", Name: "callsQuestionById"}:      true,
		{Path: "calls/queries.memql", Name: "callsQuestionPage"}:      true,
		{Path: "calls/queries.memql", Name: "callsReportBudget"}:      true,
		{Path: "calls/queries.memql", Name: "callsReportAudit"}:       true,
		{Path: "calls/mutations.memql", Name: "saveCallsQuestion"}:    true,
		// Call transcripts: native reader, host, room and delivery gates own every read and write of
		// the transcript rows; a caller-scoped read would hand every call's words to the site's owner.
		{Path: "calls/queries.memql", Name: "callsTranscriptById"}:           true,
		{Path: "calls/queries.memql", Name: "callsTranscriptsDue"}:           true,
		{Path: "calls/queries.memql", Name: "callsTranscriptSegmentsByIds"}:  true,
		{Path: "calls/queries.memql", Name: "callsTranscriptDeliveryById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsTranscript"}:         true,
		{Path: "calls/mutations.memql", Name: "saveCallsTranscriptSegment"}:  true,
		{Path: "calls/mutations.memql", Name: "saveCallsTranscriptDelivery"}: true,
		{Path: "calls/mutations.memql", Name: "saveCallsReport"}:             true,
		{Path: "calls/mutations.memql", Name: "createCallsReportAudit"}:      true,
		// The native calls session authorizes publication on this key. The site owner
		// is shared by its host accounts and cannot distinguish their booking pages.
		{Path: "calls/queries.memql", Name: "callsBookingPageById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsBookingPage"}: true,
		// A saved private room is its Callkey holder's, and every Callkey of a site writes
		// as the one site owner, so the row's owner cannot tell one holder's rooms from
		// another's. The native check is a person's own signed-in session of the room's
		// Callkey (integrations/calls private_rooms.go), which no caller term can express.
		{Path: "calls/queries.memql", Name: "callsPrivateRoomById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsPrivateRoom"}: true,
		// Room-code digests, camera-viewing bindings and report destinations are native
		// capabilities of one Callkey. Every holder borrows the same site owner, so only
		// the checked code, key, session, room, seat and grant can authorize these rows.
		{Path: "calls/queries.memql", Name: "callsPrivateRoomByCodeDigest"}:   true,
		{Path: "calls/queries.memql", Name: "callsCameraViewingById"}:         true,
		{Path: "calls/queries.memql", Name: "callsCameraReportAddressById"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsCameraViewing"}:       true,
		{Path: "calls/mutations.memql", Name: "saveCallsCameraReportAddress"}: true,
		// A borrowed owner is not an occupied room host or delegated source owner.
		// Native checks bind runs, private instructions and media lease secrets to
		// the current site/session/grant; caller row ownership alone cannot do so.
		{Path: "calls/mutations.memql", Name: "saveCallsWorkflowState"}:       true,
		{Path: "calls/mutations.memql", Name: "saveCallsResourceState"}:       true,
		{Path: "calls/queries.memql", Name: "callsWorkflowStateById"}:         true,
		{Path: "calls/queries.memql", Name: "callsResourceStateById"}:         true,
		{Path: "calls/queries.memql", Name: "callsPendingCalendarDeliveries"}: true,
		{Path: "calls/queries.memql", Name: "callsWorkflowStates"}:            true,
		{Path: "calls/queries.memql", Name: "callsResourceStates"}:            true,
		{Path: "calls/queries.memql", Name: "callsResourceLegacyStates"}:      true,
		// A borrowed site-owner actor is not a verified payer or provider. Only
		// native signed-provider/account gates may journal paid credit and age proof.
		{Path: "calls/mutations.memql", Name: "createCallsCommerceState"}: true,
		{Path: "calls/mutations.memql", Name: "updateCallsCommerceState"}: true,
		{Path: "calls/queries.memql", Name: "callsCommerceStateById"}:     true,
		// Financial admission needs a complete cross-site inventory; client actor
		// scoping would undercount liabilities and cannot authorize these reads.
		{Path: "calls/queries.memql", Name: "callsCommerceStates"}:   true,
		{Path: "calls/queries.memql", Name: "callsCommerceRooms"}:    true,
		{Path: "calls/queries.memql", Name: "callsCommerceAccounts"}: true,
		// Passkey-approved grants and atomic spending receipts are native authority,
		// never editable through the site-owner actor or generic generated SDK.
		// Pre-approval proposals have no client account actor. Native proposal identity,
		// pending-credential and bounded-inventory checks are the authority boundary.
		{Path: "calls/queries.memql", Name: "callsBootstrapById"}:     true,
		{Path: "calls/queries.memql", Name: "callsBootstrapsForSite"}: true,
		{Path: "calls/mutations.memql", Name: "saveCallsBootstrap"}:   true,
		{Path: "calls/mutations.memql", Name: "saveCallsDelegation"}:  true,
		// Family consent and browser bindings require the native guardian/child protocol.
		// actor.userId scoping alone cannot establish parental consent or supervision.
		{Path: "calls/queries.memql", Name: "callsFamilyById"}:        true,
		{Path: "calls/queries.memql", Name: "callsFamilyByToken"}:     true,
		{Path: "calls/queries.memql", Name: "callsFamilyForSession"}:  true,
		{Path: "calls/queries.memql", Name: "callsFamilyForRoom"}:     true,
		{Path: "calls/mutations.memql", Name: "saveCallsFamily"}:      true,
		{Path: "calls/queries.memql", Name: "callsDelegationById"}:    true,
		{Path: "calls/queries.memql", Name: "callsDelegationsForKey"}: true,
		// First claim is authorized by the unclaimed calls session plus a verified WebAuthn ceremony, never the borrowed site owner alone.
		{Path: "calls/mutations.memql", Name: "claimCallsKey"}: true,
		// Credential revocation cleanup requires a verified calls account, not the borrowed site-owner actor alone.
		{Path: "calls/queries.memql", Name: "callsSeatsForCredential"}: true,
		// Calls passkey material is protocol-only authority. A client actor cannot prove a calls cookie or a fresh WebAuthn assertion.
		{Path: "calls/queries.memql", Name: "callsCredentialByDigest"}: true,
		{Path: "calls/queries.memql", Name: "callsCredentialById"}:     true,
		{Path: "calls/queries.memql", Name: "callsCredentialsForKey"}:  true,
		{Path: "calls/mutations.memql", Name: "createCallsCredential"}: true,
		{Path: "calls/mutations.memql", Name: "updateCallsCredential"}: true,
		// The calls capability: only the calls integration reads or writes these rows, as the site owner or the cluster; a client-callable digest lookup would be an oracle for guessed secrets.
		{Path: "calls/queries.memql", Name: "callsKeyById"}:                    true,
		{Path: "calls/queries.memql", Name: "callsKeyByDigest"}:                true,
		{Path: "calls/queries.memql", Name: "callsSessionById"}:                true,
		{Path: "calls/queries.memql", Name: "callsSessionByTokenDigest"}:       true,
		{Path: "calls/queries.memql", Name: "callsRoomById"}:                   true,
		{Path: "calls/queries.memql", Name: "callsRoomByGuestDigest"}:          true,
		{Path: "calls/queries.memql", Name: "callsRoomByHostDigest"}:           true,
		{Path: "calls/queries.memql", Name: "callsOpenRoomsForKey"}:            true,
		{Path: "calls/queries.memql", Name: "callsOpenRoomsOnServer"}:          true,
		{Path: "calls/queries.memql", Name: "callsSeatById"}:                   true,
		{Path: "calls/queries.memql", Name: "callsSeatsForRoom"}:               true,
		{Path: "calls/queries.memql", Name: "callsSeatsForRooms"}:              true,
		{Path: "calls/queries.memql", Name: "callsQueueEntryById"}:             true,
		{Path: "calls/queries.memql", Name: "callsQueueEntriesForRoom"}:        true,
		{Path: "calls/queries.memql", Name: "callsQueueEntriesForRooms"}:       true,
		{Path: "calls/queries.memql", Name: "callsScheduledCallById"}:          true,
		{Path: "calls/queries.memql", Name: "callsScheduledCallByGuestDigest"}: true,
		{Path: "calls/queries.memql", Name: "callsScheduledCallByHostDigest"}:  true,
		{Path: "calls/queries.memql", Name: "callsScheduledCallsForKey"}:       true,
		{Path: "calls/queries.memql", Name: "callsScheduledCallDigestsById"}:   true,
		{Path: "calls/queries.memql", Name: "callsMediaServerById"}:            true,
		{Path: "calls/queries.memql", Name: "callsPolicyById"}:                 true,
		{Path: "calls/queries.memql", Name: "callsWorkerCredentialByDigest"}:   true,
		{Path: "calls/queries.memql", Name: "callsWorkerCredentialById"}:       true,
		{Path: "calls/queries.memql", Name: "callsWorkerCredentialsAll"}:       true,
		{Path: "calls/queries.memql", Name: "callsActiveMediaServers"}:         true,
		{Path: "calls/queries.memql", Name: "callsMediaServersNotRemoved"}:     true,
		{Path: "calls/queries.memql", Name: "callsBookingsWithoutReserve"}:     true,
		{Path: "calls/queries.memql", Name: "callsLiveBookings"}:               true,
		{Path: "calls/queries.memql", Name: "callsPolicyForSite"}:              true,
		{Path: "calls/mutations.memql", Name: "createCallsKey"}:                true,
		{Path: "calls/mutations.memql", Name: "updateCallsKey"}:                true,
		{Path: "calls/mutations.memql", Name: "createCallsSession"}:            true,
		{Path: "calls/mutations.memql", Name: "updateCallsSession"}:            true,
		{Path: "calls/mutations.memql", Name: "createCallsRoom"}:               true,
		{Path: "calls/mutations.memql", Name: "updateCallsRoom"}:               true,
		{Path: "calls/mutations.memql", Name: "createCallsSeat"}:               true,
		{Path: "calls/mutations.memql", Name: "updateCallsSeat"}:               true,
		{Path: "calls/mutations.memql", Name: "createCallsQueueEntry"}:         true,
		{Path: "calls/mutations.memql", Name: "updateCallsQueueEntry"}:         true,
		{Path: "calls/mutations.memql", Name: "createCallsScheduledCall"}:      true,
		{Path: "calls/mutations.memql", Name: "updateCallsScheduledCall"}:      true,
		{Path: "calls/mutations.memql", Name: "createCallsMediaServer"}:        true,
		{Path: "calls/mutations.memql", Name: "updateCallsMediaServer"}:        true,
		{Path: "calls/mutations.memql", Name: "createCallsWorkerCredential"}:   true,
		{Path: "calls/mutations.memql", Name: "updateCallsWorkerCredential"}:   true,
		{Path: "calls/mutations.memql", Name: "createCallsPolicy"}:             true,
		{Path: "calls/mutations.memql", Name: "updateCallsPolicy"}:             true,
		// Private history reads/writes need authenticated per-key scope, archive confirmations and replica gates; actor.userId is only the site owner.
		{Path: "calls/queries.memql", Name: "callsHistoryById"}:                  true,
		{Path: "calls/queries.memql", Name: "callsSimulatedWalletLatest"}:        true,
		{Path: "calls/queries.memql", Name: "callsWalletEntriesForPeriod"}:       true, // Native private accounting checks authenticated key/site and complete cursor inventory.
		{Path: "calls/queries.memql", Name: "callsSimulatedWalletEntryById"}:     true,
		{Path: "calls/queries.memql", Name: "callsRoomsForFundingPass"}:          true,
		{Path: "calls/mutations.memql", Name: "createCallsSimulatedWalletEntry"}: true,
		{Path: "calls/queries.memql", Name: "callsHistoryReceiptById"}:           true,
		{Path: "calls/queries.memql", Name: "callsHistorySyncById"}:              true,
		{Path: "calls/queries.memql", Name: "callsHistoryForKey"}:                true,
		{Path: "calls/queries.memql", Name: "callsHistorySourceRooms"}:           true,
		{Path: "calls/queries.memql", Name: "callsHistorySourceBookings"}:        true,
		{Path: "calls/queries.memql", Name: "callsHistorySourceSeats"}:           true,
		// Internal-origin source dirty probes keep replica-visible totals unknown
		// until every changed source has a version-fenced private projection.
		{Path: "calls/queries.memql", Name: "callsHistoryPendingRooms"}:    true,
		{Path: "calls/queries.memql", Name: "callsHistoryPendingBookings"}: true,
		{Path: "calls/queries.memql", Name: "callsHistoryPendingSeats"}:    true,
		{Path: "calls/mutations.memql", Name: "createCallsHistory"}:        true,
		{Path: "calls/mutations.memql", Name: "updateCallsHistory"}:        true,
		{Path: "calls/mutations.memql", Name: "createCallsHistoryReceipt"}: true,
		{Path: "calls/mutations.memql", Name: "updateCallsHistoryReceipt"}: true,
		{Path: "calls/mutations.memql", Name: "createCallsHistorySync"}:    true,
		{Path: "calls/mutations.memql", Name: "updateCallsHistorySync"}:    true,
		// Invitation receipts and budgets are private effect coordination. A
		// caller's actor cannot establish the calls host session or guest-token
		// proof, nor replace the shared gates and version fences around a send.
		{Path: "calls/queries.memql", Name: "callsInvitationById"}:           true,
		{Path: "calls/queries.memql", Name: "callsInvitationLinkById"}:       true,
		{Path: "calls/queries.memql", Name: "callsInvitationsForRoom"}:       true,
		{Path: "calls/queries.memql", Name: "callsInvitationBudget"}:         true,
		{Path: "calls/mutations.memql", Name: "createCallsInvitation"}:       true,
		{Path: "calls/mutations.memql", Name: "createCallsInvitationLink"}:   true,
		{Path: "calls/mutations.memql", Name: "updateCallsInvitation"}:       true,
		{Path: "calls/mutations.memql", Name: "createCallsInvitationBudget"}: true,
		{Path: "calls/mutations.memql", Name: "updateCallsInvitationBudget"}: true,
		// actor.userId alone cannot enforce private credential admission, sealed
		// address values, revision fencing or separation of research/attestation.
		{Path: "worker/mutations.memql", Name: "storeWorkerEnergyProfile"}: true,
		// Capacity and revision admission cannot be replaced by actor.userId scoping.
		{Path: "worker/mutations.memql", Name: "setWorkerModelSetup"}: true,
		// Reports require a bounded harness turn; the singleton is seeded without an actor.
		{Path: "models/mutations.memql", Name: "recordModelCatalogReview"}:          true,
		{Path: "models/mutations.memql", Name: "createCatalogResearchSettings"}:     true,
		{Path: "email/queries.memql", Name: "emailSendOperationByProviderId"}:       true,
		{Path: "email/queries.memql", Name: "emailUnindexedConnections"}:            true,
		{Path: "email/queries.memql", Name: "emailReadyFeedbackOrganizations"}:      true,
		{Path: "email/mutations.memql", Name: "indexEmailConnectionState"}:          true,
		{Path: "campaigns/queries.memql", Name: "providerCountersToRepair"}:         true,
		{Path: "campaigns/queries.memql", Name: "providerCounterCampaignById"}:      true,
		{Path: "campaigns/queries.memql", Name: "providerCounterLedger"}:            true,
		{Path: "campaigns/mutations.memql", Name: "repairProviderCampaignCounters"}: true,
		{Path: "campaigns/mutations.memql", Name: "markProviderCounterRepair"}:      true,
		{Path: "campaigns/mutations.memql", Name: "liftOrganizationSuppression"}:    true,
		{Path: "campaigns/mutations.memql", Name: "clearProviderCounterRepair"}:     true,
		{Path: "campaigns/queries.memql", Name: "providerDeliveryById"}:             true,
		{Path: "campaigns/queries.memql", Name: "providerConsentById"}:              true,
		{Path: "campaigns/mutations.memql", Name: "recordProviderDelivery"}:         true,
		{Path: "campaigns/mutations.memql", Name: "recordProviderBounce"}:           true,
		// The row lane's status read; reached only from campaignRowMessageStatus, which refuses a call without internal origin.
		{Path: "campaigns/queries.memql", Name: "deliveriesByRequestIds"}: true,
		// Durable email automation coordination; public callers use gated capabilities.
		{Path: "campaigns/queries.memql", Name: "deferredSingleSendById"}:         true,
		{Path: "campaigns/mutations.memql", Name: "settleDeferredSingleSend"}:     true,
		{Path: "campaigns/queries.memql", Name: "deferredSingleSends"}:            true,
		{Path: "campaigns/queries.memql", Name: "activeJourneys"}:                 true,
		{Path: "campaigns/queries.memql", Name: "journeysToRetire"}:               true,
		{Path: "campaigns/queries.memql", Name: "dueEnrollmentsForJourney"}:       true,
		{Path: "campaigns/queries.memql", Name: "openEnrollmentsForJourney"}:      true,
		{Path: "campaigns/queries.memql", Name: "newestJourneyEnrollment"}:        true,
		{Path: "campaigns/queries.memql", Name: "journeyEnrollmentById"}:          true,
		{Path: "campaigns/queries.memql", Name: "audienceJoinersSince"}:           true,
		{Path: "campaigns/queries.memql", Name: "audienceConfirmationsSince"}:     true,
		{Path: "campaigns/queries.memql", Name: "waitingEnrollmentsForRecipient"}: true,
		{Path: "campaigns/queries.memql", Name: "recipientJourneyEnrollments"}:    true,
		{Path: "campaigns/mutations.memql", Name: "confirmRecipientSubscription"}: true,
		{Path: "campaigns/mutations.memql", Name: "addRecipient"}:                 true,
		{Path: "campaigns/mutations.memql", Name: "setRecipientSubscription"}:     true,
		{Path: "campaigns/queries.memql", Name: "failedEnrollmentsForJourney"}:    true,
		{Path: "campaigns/mutations.memql", Name: "restartRecipientMembership"}:   true,
		{Path: "campaigns/mutations.memql", Name: "createJourney"}:                true,
		{Path: "campaigns/mutations.memql", Name: "updateJourney"}:                true,
		{Path: "campaigns/mutations.memql", Name: "setJourneyStatus"}:             true,
		{Path: "campaigns/mutations.memql", Name: "recordJourneyDrain"}:           true,
		{Path: "campaigns/mutations.memql", Name: "enrollJourneyRecipient"}:       true,
		{Path: "campaigns/mutations.memql", Name: "advanceJourneyEnrollment"}:     true,
		{Path: "campaigns/mutations.memql", Name: "nudgeJourneyEnrollment"}:       true,
		// The send queue (Review R3, finding F2). A job is an instruction the
		// drain carries out under the owner and account it names, and its rows
		// have no owner to scope by: the person who starts a send is not the
		// person a job names. The clusterOwner tier admitted the cluster owner's
		// own session and the operator credential, so only the engine's own Go
		// writes it now (Store.EnqueueSend, Store.UpdateJob).
		{Path: "campaigns/mutations.memql", Name: "enqueueCampaignSend"}: true,
		{Path: "campaigns/mutations.memql", Name: "updateSendJob"}:       true,
		// The email statistics walk (the 2026-11-08 statistics design, D10 and
		// D18) is a sweep: its one reader is builtin emailStatisticsRollup's
		// maintenance principal, and what it reads is every organization's
		// rows at once, which no caller-scoped filter can express. The three
		// source reads, the two attribution lookups and the two that leave a
		// test run and the testing audience out are the whole of it.
		{Path: "campaigns/queries.memql", Name: "deliveriesWrittenSince"}:       true,
		{Path: "campaigns/queries.memql", Name: "engagementEventsWrittenSince"}: true,
		{Path: "campaigns/queries.memql", Name: "consentEventsWrittenSince"}:    true,
		{Path: "campaigns/queries.memql", Name: "journeyEnrollmentsByIds"}:      true,
		{Path: "campaigns/queries.memql", Name: "recipientAudiencesByIds"}:      true,
		{Path: "campaigns/queries.memql", Name: "campaignTestRunsByIds"}:        true,
		{Path: "campaigns/queries.memql", Name: "testingAudiencesByIds"}:        true,

		// Webhook resolution has no signed-in user. The connector's internal
		// cluster-owner actor walks the installation directory at one snapshot;
		// per-user scoping would silently discard other configured stores.
		{Path: "shopify/overlay/queries.memql", Name: "storesForConnector"}: true,
		// The store statistics walk (the 2026-11-11 store statistics design)
		// reads every organization's stores at once. A mirror row has no owner
		// to scope an actor against -- its store is the only key it has -- and
		// the one reader is the statistics walk under its maintenance principal.
		// Each also spells `actor.isClusterOwner == true` out; both locks are
		// shown to hold alone in integrations/shopify's
		// TestTheStatisticsReadsAnswerNothingToAReaderAndRowsToAClusterOwner.
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsOrdersChanged"}:  true,
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsLinesChanged"}:   true,
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsRefundsChanged"}: true,
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsOrderBuyers"}:    true,
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsShop"}:           true,
		// The store directory: the walk figures every configured store, which
		// per-user scoping would cut to one person's.
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsStores"}: true,
		// The store row as it stood at an instant, which the walk reads to find
		// when a store first existed; same reader, same reason.
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsStoreAt"}: true,
		// After sales/site/store admission, the statistics handler reads only
		// the bound store's installation markers under maintenance authority.
		{Path: "shopify/overlay/queries.memql", Name: "storeStatisticsConnection"}: true,
		// Capture belongs to the installation's restricted test inbox, not
		// actor.userId: identity mail can precede a recipient account. Only
		// the capture service writes encrypted bodies; the public read capability
		// checks a signed-in owner/developer before borrowing that service actor.
		{Path: "email/mutations.memql", Name: "recordCapturedEmail"}: true,
		{Path: "email/queries.memql", Name: "capturedEmails"}:        true,
		// These bounded page/detail sources have the same installation-wide
		// custody as capturedEmails, including mail for recipients without an
		// account. Caller-scoping cannot authorize shared sealed test messages:
		// the native Inbox capability first admits a real owner/developer,
		// then borrows email-capture authority and enforces the seven-day window.
		// Ordinary client-origin calls (even owner/developer) remain forbidden.
		// Proof: integrations/email TestInboxPagesAuthorizeBeforeStorage and
		// TestInboxPagesExecuteAgainstEncryptedStorage exercise both boundaries.
		{Path: "email/queries.memql", Name: "capturedEmailsPage"}: true,
		{Path: "email/queries.memql", Name: "capturedEmailById"}:  true,
		// Azure sessions and transport credentials are sealed after explicit
		// operator/organization authorization. Per-user row scoping cannot
		// model one organization's connection consumed by multiple workers.
		{Path: "email/mutations.memql", Name: "storeEmailConnectionState"}: true,
		{Path: "email/queries.memql", Name: "emailConnectionStateById"}:    true,
		// Provider receipts belong to the organization's shared transport, not
		// the user whose replica submitted a message. The internal poller spans
		// organizations; the public projection first checks real organization
		// management authority and omits encrypted contents and private routing.
		{Path: "email/mutations.memql", Name: "storeEmailSendOperation"}:  true,
		{Path: "email/queries.memql", Name: "emailSendOperationById"}:     true,
		{Path: "email/queries.memql", Name: "emailPendingSendOperations"}: true,
		{Path: "email/queries.memql", Name: "emailRecentSendOperations"}:  true,
		// Shopify's outbox delivers rows under its connector actor, which has
		// no actor.userId. These row-id reads keep the concept's mirroredTo
		// admission: Shopify may read its source, another connector may not,
		// and serverOnly refuses even an owner arriving through the client
		// wire. An owner conjunct would leave every delivery source invisible.
		{Path: "commerce/queries.memql", Name: "productContentForPropagation"}:      true,
		{Path: "commerce/queries.memql", Name: "customerNoteForPropagation"}:        true,
		{Path: "commerce/queries.memql", Name: "companyLocationNoteForPropagation"}: true,
		{Path: "commerce/queries.memql", Name: "creditLimitForPropagation"}:         true,
		// Ownership alone cannot prevent forged assistant replies/action evidence.
		{"os/ask.memql", "saveAskConversation"}: true,
		// epic memql#4800. The accounts seed's existence probe. It runs from
		// the seedSelfAccount automation at system.startup, under the engine's
		// own system actor, before any person has signed in -- so actor.userId
		// is empty for the only caller it will ever have, and the composite
		// tier its five siblings in that file carry would evaluate against
		// nobody. That is not merely a read returning nothing: the automation
		// gates the CREATE on this read being empty, so a filter that always
		// answered empty would re-create v1:accounts:account:self on every
		// boot, which is exactly the clobbering D3 forbids. Caller-scoping is
		// impossible because there is no caller; @serverOnly is what keeps an
		// ungated projection of the contact fields off the wire, and the app
		// reads the same row through clientAccountById.
		{Path: "accounts/queries.memql", Name: "existingSelfAccount"}: true,

		// epic memql#5166, the role catalog's raw writes. The client-reachable
		// path is `roleCreate` / `roleUpdate` / `roleDeactivate` in
		// dsl/rbac/builtins.memql, which apply the guards these mutations have
		// none of: a rank strictly below the creator's, a rank no rung already
		// holds, a slug no role or alias already claims, and every grant one
		// the creator holds.
		//
		// Caller-scoping is not the missing piece and could not be written.
		// The catalog is deployment-wide reference data with no owner field --
		// every principal reads the whole ladder by design, because a client
		// that cannot see a rung cannot rank it -- so there is no per-row
		// predicate that expresses "you may not mint a role above yourself".
		// That rule is relational (creator's rank versus the new rank) and
		// set-valued (the grants against the creator's own), which is Go.
		//
		// The SeedMaterializer keeps writing through both: its write path
		// stamps internal origin, which is what @serverOnly admits.
		{Path: "rbac/mutations.memql", Name: "createRole"}:       true,
		{Path: "rbac/mutations.memql", Name: "createCapability"}: true,

		// The release-curated model catalog is global reference data with no
		// owner field. An actor.userId filter cannot authorize changing release
		// curation. Only the internal system seed path writes these rows;
		// clients use modelProfileAdd/Remove for non-curated operator entries.
		// The curated-row write guard independently refuses non-system actors.
		{Path: "models/mutations.memql", Name: "createModelProfile"}: true,

		// epic memql#5165. The boot backfill's sweep set. It runs from the
		// seed materializer at startup under the system actor -- the same
		// position usersForSeedSweep is in -- so actor.userId names nobody,
		// and the @requiresRank floor its Accounts-app sibling carries would
		// have no role to clear. Scoping it to one person would backfill only
		// that person's accounts, leaving every other client's people unable
		// to reach their work.
		{Path: "accounts/queries.memql", Name: "accountsForGroupSweep"}: true,

		// epic memql#5165, section F. The domain walk's work list. It runs
		// from a scheduled automation under the engine's own actor, so
		// actor.userId names nobody -- and scoping it to one person would
		// leave every other client's domain unverified forever, which
		// presents as "our DNS record is not being seen" with the record
		// published correctly.
		{Path: "accounts/queries.memql", Name: "accountsForDomainWalk"}: true,

		// epic memql#5165, D9. Domain join's lookup, and caller-scoping it
		// would break the feature outright rather than merely being
		// unavailable: it runs at ARRIVAL, from invitation acceptance and
		// first sign-in, where the caller IS the person being provisioned
		// and they own no account at all. All three of its conditions --
		// active, verified, joining -- are in the filter rather than in the
		// Go that reads it, because a condition checked after a broader read
		// is one somebody can drop while the read keeps working.
		{Path: "accounts/queries.memql", Name: "accountForDomainJoin"}: true,

		// epic memql#5165, section F. The walk's writer. Every field is
		// optional because the walk advances a row by one state per pass and
		// the fields differ per state; a caller-scoped version is meaningless
		// because the writer is the reconciler, not a person. The account
		// rows keep their composite owner tier, which is what decides who can
		// READ what this writes.
		{Path: "accounts/mutations.memql", Name: "recordAccountDomainCheck"}: true,
		// The successful first-claim coordinator writes the reserved self row
		// before a completed owner session exists. Only it may associate the
		// verified claim user after mandatory passkey completion, under the
		// database claim lock; ordinary forms cannot choose the owner.
		{Path: "accounts/mutations.memql", Name: "configureClusterAccount"}: true,

		// epic memql#5165, D2. Both group writers, and the argument is the
		// concept's shape rather than the caller's: v1:identity:group and
		// v1:identity:groupMembership are UNOWNED -- ownerUserId is present
		// and always empty, because the rows are the deployment's record of
		// who reaches which client's work rather than anybody's property.
		//
		// So there is no field for actor.userId to compare against, and the
		// membership row makes the point sharply: its natural owner field
		// would be `userId`, the member -- and an owned row admits its
		// OWNER'S INSERTS, so scoping it would hand every person on the
		// cluster a primitive for writing themselves into any client's group.
		// Authorization is the caller's capability and rank, checked in Go by
		// integrations/groups before either of these runs.
		{Path: "identity/mutations.memql", Name: "writeGroup"}:           true,
		{Path: "identity/mutations.memql", Name: "writeGroupMembership"}: true,

		// epic memql#4966, the work spine's promotion path. Both of these
		// write the engine's OWN EVIDENCE about a template -- the catalog key
		// that decides whether a later goal is served without a model, and the
		// reliability that decides how far a template has earned being replayed.
		// Caller-scoping is not the missing piece: the rows are already
		// owner-stamped and a caller can only reach their own constructs. What
		// is missing is that a caller may not make these ASSERTIONS at all. A
		// browser able to write goalSignature could point any goal at any
		// template of theirs and have compile replay it as an exact match; one
		// able to write reliability could promote an unproven template into the
		// path that skips verification. Both are the engine's judgement about
		// what has actually succeeded, and a tier cannot say "these are yours
		// and still not yours to write".
		{Path: "authoring/mutations.memql", Name: "recordConstructGoalSignature"}: true,

		// memql#6022. A bundle that reads active is armed on every replica --
		// the boot re-arm, each reconcile pass and the arm broadcast all follow
		// the row -- so `active` is the claim that the gates passed. Scoping to
		// actor.userId is not the missing piece: the bundle IS its owner's, and
		// the owner is exactly who the gates stand in front of. What a caller
		// may not do is make the claim at all; the gated activation and the
		// durable promote write it under internal origin, and the breaker's
		// pause is the system's own decision. Raw writes are held at the write
		// chokepoint too (component/memql/authoring_bundle_activation_write_guard.go).
		{Path: "authoring/mutations.memql", Name: "activateAuthoringBundle"}:  true,
		{Path: "authoring/mutations.memql", Name: "setAuthoringBundleStatus"}: true,
		// The same argument for a bundle's MEMBERS: an active bundle arms every
		// construct it holds, so a construct joining a bundle is a claim that
		// the bundle's gates saw it. The pipelines that run the gates write
		// them, under internal origin, while the bundle reads draft; the write
		// guard holds raw writes to the same rule
		// (component/memql/authoring_construct_write_guard.go).
		{Path: "authoring/mutations.memql", Name: "createAuthoringConstruct"}: true,
		// And a bundle COMING TO EXIST (memql#6022): an email or
		// routing rule's bundle id is derived from its owner and the rule, so
		// the id a person's next activation writes is known before it is
		// written, and a bundle another person created there first was theirs
		// -- the owner's activation refused at a row it did not own. Only the
		// server pipelines create a bundle, each deriving for its own owner or
		// minting a fresh id; the create guard holds raw writes to the same
		// rule (component/memql/authoring_bundle_create_write_guard.go).
		{Path: "authoring/mutations.memql", Name: "createAuthoringBundle"}: true,
		// And a GATE'S VERDICT (memql#6022): the claim that a gate ran. A work
		// template runs from a bundle only once it reads validated, and a bundle
		// activates only from dryRunPassed, so the server pipelines that run the
		// gates record them, under internal origin; the verdict guard holds raw
		// writes to the same rule
		// (component/memql/authoring_bundle_verdict_write_guard.go).
		{Path: "authoring/mutations.memql", Name: "recordBundleValidation"}: true,
		{Path: "authoring/mutations.memql", Name: "recordBundleDryRun"}:     true,

		// epic memql#4966. workRunsInFlight is the wait-and-abandon sweep's
		// read. (A2 briefly carried a closeWorkGoal beside it; epic A3's
		// updateWorkGoal is the same write with a wider argument list, so
		// there is one writer now and it carries A3's own entry.)
		//
		// Caller-scoping this read would not
		// merely be wrong, it would be SILENT. The sweep must see every
		// owner's parked runs: a person whose run is stranded on a replica
		// that has gone cannot resume it themselves, which is the entire
		// reason the sweep exists. Under an owner conjunct the automation's
		// actor matches nothing, the read answers ZERO ROWS AND NO ERROR, and
		// a sweep that resumes nothing is indistinguishable from a cluster
		// with nothing parked.
		{Path: "work/queries.memql", Name: "workRunsInFlight"}:                  true,
		{Path: "authoring/mutations.memql", Name: "recordConstructReliability"}: true,

		// epic memql#5408, the certification ladder's three writes.
		//
		// recordProcedure and recordConstructLadder are recordConstructReliability's
		// argument, sharper. The rung decides whether a goal is served WITHOUT A
		// MODEL, and the procedure payload is the code a trusted procedure then
		// runs on the person's behalf, so a caller able to write either could skip
		// the shadow evidence and the one human approval the ladder exists to
		// require. The rows are already the caller's own, so caller-scoping
		// narrows nothing that matters: what must hold is that a caller cannot
		// make these ASSERTIONS at all, which a tier cannot say.
		//
		// createLadderPolicy has no owner to scope to in the first place. The
		// ladder's values are the deployment's -- v1:authoring:ladderPolicy
		// carries no owner field -- so an actor.userId filter would have nothing
		// to compare, and inventing one would give every person a private ladder.
		// The one writer is the seed materializer under internal origin, and the
		// concept keeps the cluster-owner write rule behind this annotation.
		{Path: "authoring/mutations.memql", Name: "recordProcedure"}:       true,
		{Path: "authoring/mutations.memql", Name: "recordConstructLadder"}: true,
		{Path: "authoring/mutations.memql", Name: "createLadderPolicy"}:    true,

		// epic memql#5414, intervention, feedback and reuse.
		//
		// reassertWorkStepVersion is createWorkStep's argument: a step row is
		// the engine's testimony about what ran, and which version is current is
		// the run's head, decided by integrations/work after it checked the
		// caller owns the run. An owner able to write it could re-assert a
		// version with any content they typed -- a forged execution record,
		// however correctly attributed.
		//
		// recordConstructReuse and recordConstructReuseOverride are the reuse
		// label's two writers. The label decides which constructs the section
		// near tier may serve a future goal from, so only the sweep that counted
		// may write the evidence, and the override's VERSION is the server's
		// count -- a caller-scoped write would let a client choose the version
		// and rewrite an earlier override instead of adding one.
		//
		// createFeedbackPolicy is createLadderPolicy's twin: the values are the
		// deployment's, the concept carries no owner field, and the one writer is
		// the seed materializer under internal origin.
		{Path: "work/mutations.memql", Name: "reassertWorkStepVersion"}:           true,
		{Path: "authoring/mutations.memql", Name: "recordConstructReuse"}:         true,
		{Path: "authoring/mutations.memql", Name: "recordConstructReuseOverride"}: true,
		{Path: "work/mutations.memql", Name: "createFeedbackPolicy"}:              true,

		// epic memql#4819 / memql#4820 D15. The six campaign-lifecycle and
		// progress writers. Every one of them is reached ONLY through the
		// `campaign*` builtins, which do the authorization first -- an owned-tier
		// read of the campaign under the CALLER's own actor -- and then run the
		// preflight the send depends on. The header of dsl/campaigns/mutations.memql
		// has claimed since memql#3348 that they are "only ever reached through the
		// builtins", and until now NOTHING enforced it: a browser holding a
		// campaign id could flip its status to "sending" with no send job behind
		// it, or stamp counters that never happened, desyncing the row from the
		// engine. Caller-scoping is not the missing piece (they are already
		// owner-stamped and a caller can only reach their own rows); what is
		// missing is that a caller may not perform these transitions AT ALL,
		// which is what @serverOnly says and a tier cannot.
		// Template content and readiness share a cross-replica revision gate.
		// Caller scoping admits authorized writers but cannot enforce that gate;
		// direct writes could overwrite a concurrent edit or publish stale copy.
		// campaignSaveTemplate retains the actor and checks organization rights.
		{Path: "campaigns/mutations.memql", Name: "createTemplate"}: true,
		{Path: "campaigns/mutations.memql", Name: "updateTemplate"}: true,
		// Layout content shares the template revision gate; campaignSaveLayout
		// retains the actor and checks organization rights.
		{Path: "campaigns/mutations.memql", Name: "createEmailLayout"}:      true,
		{Path: "campaigns/mutations.memql", Name: "updateEmailLayout"}:      true,
		{Path: "campaigns/mutations.memql", Name: "startCampaign"}:          true,
		{Path: "campaigns/mutations.memql", Name: "pauseCampaign"}:          true,
		{Path: "campaigns/mutations.memql", Name: "resumeCampaign"}:         true,
		{Path: "campaigns/mutations.memql", Name: "scheduleCampaign"}:       true,
		{Path: "campaigns/mutations.memql", Name: "updateCampaignProgress"}: true,
		{Path: "campaigns/mutations.memql", Name: "recordCampaignDelivery"}: true,
		// An organization's brand kit has a revision gate of its own, keyed by
		// the organization; campaignSaveBrandKit retains the actor, checks
		// organization rights and stores the caller's Library pictures as data:
		// pictures every member can read.
		{Path: "campaigns/mutations.memql", Name: "createBrandKit"}: true,
		{Path: "campaigns/mutations.memql", Name: "updateBrandKit"}: true,
		// memql#4823. The open/click writer. Its HTTP callers are an
		// unauthenticated mail client fetching an image and an unauthenticated
		// browser following a redirect, so there is no actor to scope by and the
		// only authorization is the HMAC-signed token the handler verifies before
		// it derives a single argument. @serverOnly is the second wall: even
		// holding a valid token, nothing client-reachable can write this row.
		{Path: "campaigns/mutations.memql", Name: "recordEngagementEvent"}: true,
		// The public opt-out has a verified HMAC, not an actor.userId session.
		// Only its handler derives organization/digest and writes engine state;
		// actor scoping would either exclude mail clients or admit forged claims.
		{Path: "campaigns/mutations.memql", Name: "recordOrganizationSuppression"}: true,
		// Rejoining also comes from a mailed token, without an actor.userId
		// session. Caller ownership cannot prove renewed consent. The verified
		// preferences handler records that consent under shared locks before
		// lifting only the token's organization opt-out, never a safety block.
		// An actor may request a send, but only the provider adapter can attest
		// that an attempt began. The receipt and its replay read are private.
		// Ownership cannot attest locked scheduling or a committed occurrence.
		// Newsletter configuration requires multi-resource preflight; signup receipts
		// attest consent, enrollment and a reviewed snapshot; progress attests delivery.
		// The queue scan spans owners and rechecks each captured actor before sending.
		{Path: "campaigns/mutations.memql", Name: "configureNewsletter"}:     true,
		{Path: "campaigns/mutations.memql", Name: "recordNewsletterSignup"}:  true,
		{Path: "campaigns/mutations.memql", Name: "updateNewsletterWelcome"}: true,
		{Path: "campaigns/queries.memql", Name: "pendingNewsletterWelcomes"}: true,

		{Path: "campaigns/mutations.memql", Name: "configureCampaignSeries"}: true,
		// A caller-scoped write cannot establish the testing audience choice,
		// cross-organization agreement, or the serialized idempotent run.
		{Path: "campaigns/mutations.memql", Name: "saveCampaignTestSettings"}: true,
		{Path: "campaigns/mutations.memql", Name: "createCampaignTestRun"}:    true,
		{Path: "campaigns/mutations.memql", Name: "advanceCampaignSeries"}:    true,
		{Path: "campaigns/queries.memql", Name: "dueCampaignSeries"}:          true,
		{Path: "campaigns/mutations.memql", Name: "recordCampaignSingleSend"}: true,
		{Path: "campaigns/queries.memql", Name: "campaignSingleSendById"}:     true,
		// memql#4829. The engine's own account of what it made of an event-email
		// rule -- which bundle and construct it generated, whether activation
		// succeeded, and how many times the rule has fired. The value of these
		// fields is precisely that they are the ENGINE's observation rather than a
		// claim: a caller who could set status:"active" would be asserting a live
		// automation that does not exist, and one who could set firedCount would
		// be editing the evidence. The rule's FORM stays client-writable through
		// createEmailRule / updateEmailRule / setEmailRuleStatus.
		{Path: "campaigns/mutations.memql", Name: "recordEmailRuleGeneration"}: true,
		{Path: "campaigns/mutations.memql", Name: "recordEmailRuleFiring"}:     true,
		{Path: "identity/queries.memql", Name: "activeUsers"}:                  true,
		{Path: "identity/queries.memql", Name: "userByEmail"}:                  true,
		{Path: "identity/queries.memql", Name: "userByIdSystem"}:               true,
		// Legal acceptance (legal-pages.md). The identity session seam records
		// the Terms of Service and Privacy Notice versions a sign-in accepts, at
		// the moment the session is minted -- inside the request that is still
		// authenticating the person, so neither the read nor the write has an
		// actor to scope to (userByIdSystem's circularity). The write is also a
		// record whose value is that the SERVICE wrote it: a self-scoped client
		// write would let a person author their own acceptance history.
		{Path: "identity/queries.memql", Name: "userLegalAcceptanceById"}: true,
		{Path: "identity/mutations.memql", Name: "recordLegalAcceptance"}: true,
		// memql#3217. The complete-set sibling of activeUsers, behind the
		// startup per-user seed sweep. @serverOnly for activeUsers' reason
		// minus most of the exposure -- its projection is userIdRef (row.id
		// alone, no @pii field), but the read still enumerates every user in
		// the cluster and cannot be caller-scoped: it runs under the seed
		// materializer's system actor at boot, where there is no requesting
		// user for actor.userId to name.
		// memql#4301/#4302. The device-bound magic-link flow's by-id read and
		// its approval write. Both run BEFORE the caller is authenticated --
		// they are steps of signing in, not things a signed-in person does --
		// so actor.userId is empty for every legitimate caller and a
		// self-scoped filter would match zero rows. The row carries no user
		// pointer to scope by either: it names an email address, and on a
		// first-time registration no user row exists until the link is
		// consumed. What authorizes them is the memql_ml binding cookie,
		// compared against the row's bindingHash in Go before either runs.
		{Path: "identity/queries.memql", Name: "magicLinkRequestById"}:      true,
		{Path: "identity/mutations.memql", Name: "approveMagicLinkRequest"}: true,
		// Client approval design, step 4 (Task FX1). The identity store's read
		// of an address's pending access request, made before it files a
		// person who waits, so an address keeps one pending request. It runs
		// BEFORE anybody is authenticated for the same reason as the two
		// above -- the person waiting has no account here -- and the row names
		// an email address, not a user, so there is nothing to scope by. The
		// store asks it under internal origin and matches the address in Go.
		{Path: "identity/queries.memql", Name: "pendingAccessRequestsForEmail"}: true,
		// The read behind "does this verified session still stand" (design
		// note in component/identity/verifier/standing.go). Every node makes
		// it, by the token's `sid`, BEFORE the request has an identity: it is
		// part of deciding whether there will be one. So there is no actor to
		// scope to (userByIdSystem's circularity, one concept over), and an
		// actor.userId filter would match nothing and refuse every session.
		// It replaced a client-reachable lookup by the bearer's hash, which
		// found a session for its first token only.
		{Path: "identity/queries.memql", Name: "authSessionByIdSystem"}: true,
		// memql#4304. The two magic-link hardening fields on v1:identity:user.
		// Both have an ADMIN caller acting on somebody else's row -- the
		// sign-in-policy RESET is the rescue path for a person who turned
		// links off and lost their passkey -- which actor.userId scoping
		// would refuse outright. The self-service caller is checked against
		// actor.userId in Go, alongside a precondition no row filter can
		// express: "holds at least one active passkey" is a fact on
		// v1:identity:identity, not on the row being written.
		{Path: "identity/mutations.memql", Name: "setUserSignInPolicy"}:     true,
		{Path: "identity/mutations.memql", Name: "setUserSharedMailbox"}:    true,
		{Path: "identity/queries.memql", Name: "usersForSeedSweep"}:         true,
		{Path: "identity/queries.memql", Name: "usersInDeletionCooldown"}:   true,
		{Path: "identity/queries.memql", Name: "usersScheduledForDeletion"}: true,
		// epic memql#4912 / memql#4913. GitHub Connect's server-held state:
		// one read and two writes over v1:identity:githubConnectState.
		//
		// Caller scoping has nobody to scope to at the moment that matters.
		// The read runs inside the callback GitHub redirects a BROWSER to,
		// carrying an OAuth code, a state value and no MemQL bearer of any
		// kind -- the person is mid-way through granting this cluster
		// authority at a different service, so actor.userId is empty and a
		// self-scoped filter would match zero rows and turn every completed
		// connect into connect_state_invalid.
		//
		// The two writes carry a `stateHash`, which IS the credential the
		// callback matches on: a client-reachable create would be a primitive
		// for minting a connect that lands a GitHub grant on an account of the
		// caller's choosing, and a client-reachable consume would let anyone
		// burn somebody else's in-flight connect. What bounds them instead is
		// a SHA-256 digest of 32 CSPRNG bytes, a ten-minute TTL, and a
		// Postgres advisory lock that spends the row exactly once.
		{Path: "identity/queries.memql", Name: "githubConnectStateByHash"}:    true,
		{Path: "identity/mutations.memql", Name: "createGithubConnectState"}:  true,
		{Path: "identity/mutations.memql", Name: "consumeGithubConnectState"}: true,
		// actor.userId stamps the personal selection's owner, but ownership is
		// not proof of provider authorization. Only the verified OAuth callback
		// may assert this active connection; a self-scoped public writer would
		// let a user forge a connection without completing Shopify approval.
		{Path: "platform/mutations.memql", Name: "recordExternalConnection"}: true,
		// epic memql#4378, the SYNC RUNTIME's own bookkeeping. Eight
		// writers over two engine-owned concepts -- an outbox queue and a
		// health timeline -- and the argument is one argument, not eight.
		//
		// Caller scoping has nobody to scope to. These rows belong to the
		// DEPLOYMENT: an outbox entry records that a change has to reach
		// an external system, and a syncState row records how far behind
		// a mirror is. Neither has an owner field, neither is any user's,
		// and the only writer is the runtime itself, acting for no user
		// under the engine's operator identity. actor.userId is empty for
		// every legitimate caller and a self-scoped filter would match
		// nothing.
		//
		// What @serverOnly adds over the concepts' clusterOwner tier is
		// the WIRE: without it, eight typed methods for driving the
		// engine's internal delivery queue are generated into both SDKs.
		// The operator surface reaches them through the Data origins
		// page's own capabilities, which carry the owner/admin gate.
		{Path: "platform/mutations.memql", Name: "markOutboxDelivering"}: true,
		{Path: "platform/mutations.memql", Name: "markOutboxDelivered"}:  true,
		{Path: "platform/mutations.memql", Name: "markOutboxFailed"}:     true,
		{Path: "platform/mutations.memql", Name: "markOutboxDead"}:       true,
		{Path: "platform/mutations.memql", Name: "retryOutboxEntry"}:     true,
		{Path: "platform/mutations.memql", Name: "discardOutboxEntry"}:   true,
		{Path: "platform/mutations.memql", Name: "upsertSyncState"}:      true,
		{Path: "platform/mutations.memql", Name: "setSyncPaused"}:        true,
		// The partial health write each sync writer makes (the backfill
		// runner, the sweep, the queue, the inbound dispatcher, the pause).
		// Same argument as upsertSyncState: the row is the DEPLOYMENT's, with
		// no owner field to scope an actor against.
		{Path: "platform/mutations.memql", Name: "patchSyncState"}: true,
		// memql#5707 review. The inbound receiver's ONE write, and the NDR
		// poller's. A staged delivery has no owner to scope to: the sender is
		// a third party that signed with a shared secret and the receiver
		// writes as a system actor, so actor.userId is empty for every
		// legitimate caller and a self-scoped filter would match nothing.
		// What must hold is PROVENANCE -- the row's `source` and `headersJson`
		// drive dispatchInboundToConnector to a connector's privacy purge --
		// and only the wire bar says a client cannot stage one. The receiver
		// and the poller stamp internal origin; call_origin_conformance_test.go
		// names both.
		{Path: "platform/mutations.memql", Name: "stageInboundRequest"}: true,
		// Its handling-state twin, for the same reason from the other side.
		// updateInboundRequestStatus writes `status`, `lastError` and
		// `processedAt` on a row that has no owner either: the concept carries
		// no @rowAuthz, so before this any authenticated caller could flip any
		// staged delivery -- mark a privacy request `processed` that no
		// connector ever worked, or `failed` one it did. The legitimate
		// writers are the datasync dispatcher (under its operator identity),
		// campaigns' feedback ingester (stamping inline via execServerOnly)
		// and product automations draining a source, whose tree-loaded step
		// context carries internal origin; none of them is a client.
		{Path: "platform/mutations.memql", Name: "updateInboundRequestStatus"}: true,
		// Store mirror, U4: putting a given-up delivery back in line resets its
		// try count and makes it due. Same row, same reason: no owner to scope
		// to, and the one writer is the datasync runtime under its operator
		// identity, reached through datasyncRequeueInbound, whose handler admits
		// only a cluster owner or the engine itself.
		{Path: "platform/mutations.memql", Name: "requeueInboundRequest"}: true,
		// memql#5480. A webhook delivery whose URL is a credential (a Discord
		// webhook's token is in its path) names the globalSecret holding it,
		// and the outbound worker POSTs the row's body to whatever that secret
		// resolves to. A client that could stage one could aim a body of its
		// choosing at any URL a cluster owner stored. actor.userId scoping
		// would not help: the row has no owner, and an owner stamp would not
		// change which secret it names. The writer is the pipelines notify
		// stage, after it has checked the person's right to the channel naming
		// the secret. This bars the named call only; a raw insert() never
		// consults @serverOnly, and component/memql's
		// outbound_protected_row_write_guard.go refuses the same row arriving
		// that way.
		{Path: "platform/mutations.memql", Name: "stageOutboundRequestToSecret"}: true,
		// Its twin for a delivery to a plain target -- the notify stage's
		// email: it stamps the row serverStaged, and the write guard then
		// refuses every write to it without internal origin, so no client can
		// fake the delivery the stage reports or retarget it. A client able to
		// call it could mint rows nobody but the server may write. actor.userId
		// scoping would not help: the row has no owner, and the property is who
		// staged it, not who asks.
		{Path: "platform/mutations.memql", Name: "stageServerOutboundRequest"}: true,
		// Its by-id read, which is how the notify stage learns the delivery
		// went. v1:platform:outboundRequest declares no tier (memql#5804), so a
		// client-reachable by-id read would hand any caller any delivery's
		// body, and there is no owner on the row for an actor.userId filter to
		// compare against. Server-side Go is the only reader.
		{Path: "platform/queries.memql", Name: "outboundRequestById"}: true,
		// epic memql#4805. The custom-domain create, plus the six writes its
		// reconciliation sweep makes on an operator's behalf.
		//
		// createCustomDomain is server-only because of the TOKEN. The value it
		// writes is what a client publishes at `TXT _memql-verify.<hostname>`
		// to prove control of the name, so a caller who CHOOSES it proves
		// nothing -- one constant published under a thousand domains would
		// verify all of them. actor.userId scoping would assert the row belongs
		// to the caller, which is not the property in question and is not even
		// expressible: the concept is clusterOwner-tier and carries no owner
		// field. What must hold is that the token was minted rather than
		// supplied, and only the Go frame that minted it knows that. The
		// client-reachable surface is the `customDomainAdd` builtin -- the same
		// split sitePublishFromArtifact already uses.
		//
		// The six sweep writers are the outbox case above, exactly: the caller
		// is the engine's own reconciliation loop under its operator identity,
		// so actor.userId is empty for every legitimate caller and a
		// self-scoped filter matches nothing. What @serverOnly adds over the
		// tier is the WIRE -- these are the engine's account of what it saw in
		// DNS and at the API server, and a client-callable version is a way to
		// tell the Domains panel a domain is `live` without anything having
		// checked.
		//
		// removeCustomDomain is deliberately NOT here. It writes no credential
		// and decides nothing the tier has not already decided: an operator
		// asks for a binding to come down, and the sweep does the rest.
		// setCustomDomainFront is not here for the same reason: the front it
		// names relaxes only the pointing check, which the sweep runs again on
		// every pass behind the ownership token.
		{Path: "platform/mutations.memql", Name: "createCustomDomain"}:                true,
		{Path: "platform/mutations.memql", Name: "recordCustomDomainCheck"}:           true,
		{Path: "platform/mutations.memql", Name: "markCustomDomainVerified"}:          true,
		{Path: "platform/mutations.memql", Name: "recordCustomDomainIssuanceFailure"}: true,
		{Path: "platform/mutations.memql", Name: "recordCustomDomainRemovalFailure"}:  true,
		{Path: "platform/mutations.memql", Name: "recordCustomDomainIssuingProgress"}: true,
		{Path: "platform/mutations.memql", Name: "markCustomDomainLive"}:              true,
		{Path: "platform/mutations.memql", Name: "markCustomDomainRemoved"}:           true,
		// epic memql#5531, storefront preview. Three writes, and each is
		// server-only for a DIFFERENT reason -- which is why they are listed
		// together rather than under one sentence.
		//
		// createSitePreviewGrant is createCustomDomain's case exactly, twice
		// over: the TOKEN DIGEST it writes is the stored form of a bearer
		// credential for an unpublished version of somebody's storefront, and
		// `expiresAt` is the only bound that credential has. A caller who picks
		// the digest picks the token; a caller who picks the expiry picks the
		// lifetime. Neither is a question about whose row it is, so actor.userId
		// scoping does not reach it -- and that scoping is already done anyway,
		// since ownerUserId is stamped from the actor and the composite owner
		// tier decides the row. `sitePreviewOpen` is the reachable surface.
		//
		// touchSitePreviewGrant has NO CALLER TO SCOPE TO. The EDGE writes it,
		// under its own synthetic cluster-owner actor, about a grant it resolved
		// by token digest; it holds nobody's credential and never learns who is
		// asking. Scoping it to the grant's owner would not help either: the
		// property is that the deployment OBSERVED the preview being served,
		// and a field its holder could write says what its writer wanted.
		//
		// recordSitePreviewObservation is the MEASUREMENT case, and it is the
		// one actor scoping most obviously cannot fix. Its ownerUserId is
		// stamped, so a caller could only ever write their own rows -- and a
		// caller scoped perfectly to themselves could still write four green
		// rows against a storefront nobody exercised, which is precisely what
		// the surface reading them exists to rule out.
		//
		// revokeSitePreviewGrant is deliberately NOT here, for
		// removeCustomDomain's reason: it writes one timestamp, carries no
		// credential, and decides nothing the tier has not already decided.
		{Path: "platform/mutations.memql", Name: "createSitePreviewGrant"}:       true,
		{Path: "platform/mutations.memql", Name: "touchSitePreviewGrant"}:        true,
		{Path: "platform/mutations.memql", Name: "recordSitePreviewObservation"}: true,

		// Deployable access codes (design record 2026-10-29). Eleven constructs,
		// and the arguments divide three ways. None of them is "caller scoping
		// was inconvenient": every write is stamped or run as the SITE'S OWNER,
		// so the composite tier already decides every row, and the annotation
		// withholds the WIRE.
		//
		// THE CREDENTIAL WRITES -- createSiteAccessCode, rotateSiteAccessCode,
		// setSiteAccessCodeExpiry. createSitePreviewGrant's case, with a code
		// for a token: the digest is the stored form of a bearer credential
		// for part of somebody's site and `expiresAt` is the only bound it has.
		// A caller who picks the digest picks the code; a caller who picks the
		// expiry picks the lifetime, outside the bounds the integration
		// enforces. rotateSiteAccessCode adds `generation`, which is what ends
		// every session of the secret being replaced -- a caller who wrote it
		// could keep sessions open past a regeneration. The reachable surface
		// is the four siteAccessCode* builtins.
		//
		// removeSiteAccessCode carries no credential, which is
		// revokeSitePreviewGrant's reason for staying reachable, and is server-only
		// regardless: an operator act that ends access must reach the audit log,
		// and only the builtin writes the event. Reachable, it would end a code
		// with no trace of who. The person behind the act is an ARGUMENT
		// (`lastChangedBy`) because the write runs as the site's owner, so the
		// actor is not them -- and an argument naming who made a change is a
		// claim a client could otherwise make about anybody.
		//
		// THE VISITOR'S WRITES AND LOOKUPS -- createSiteAccessSession,
		// endSiteAccessSession, siteAccessCodeByHash, siteAccessSessionByToken.
		// A visitor has no actor. The bff writes and reads as the owner the edge
		// stamped on the request, re-checked against the site, so the owner tier
		// DOES scope them, to that owner; what that scope cannot establish is
		// what the call CLAIMS: that a valid code was just presented (a
		// session), that the cookie's holder is the one leaving (an end). The
		// two lookups are the credential check itself, and a client-callable one
		// is an oracle for whether a guessed digest is a live code or a live
		// session. There is no write of a code for a visitor's use, by design
		// (D13): it raced the operator acts on the same row.
		//
		// siteAccessSessionLatestForCode is the list handler's read of when a
		// code was last opened, the newest session of its current generation. A
		// client-callable one is a read of session activity that skips the part
		// and the organization check.
		//
		// siteAccessCodeById and siteAccessCodeRowsForSite are the operator
		// handlers' reads of the rows they change and list. Their filters are the
		// site's composite tier with no caller term -- a term would hide the
		// codes of every site a developer manages but does not own -- so caller
		// scoping is the wrong tool. The annotation is what keeps them from being
		// a way AROUND the organization check: the shared gate judges builtins and
		// mutations and never a query, so a client-callable read over these rows
		// is a read nobody judged. Every client-callable read and write on access
		// codes is a builtin (siteAccessCodesForSite among them), and these are
		// the rows beneath them.
		{Path: "platform/mutations.memql", Name: "createSiteAccessCode"}:    true,
		{Path: "platform/mutations.memql", Name: "rotateSiteAccessCode"}:    true,
		{Path: "platform/mutations.memql", Name: "setSiteAccessCodeExpiry"}: true,
		{Path: "platform/mutations.memql", Name: "removeSiteAccessCode"}:    true,
		{Path: "platform/mutations.memql", Name: "createSiteAccessSession"}: true,
		{Path: "platform/mutations.memql", Name: "endSiteAccessSession"}:    true,
		{Path: "platform/queries.memql", Name: "siteAccessCodeById"}:        true,
		{Path: "platform/queries.memql", Name: "siteAccessCodeRowsForSite"}: true,
		{Path: "platform/queries.memql", Name: "siteAccessCodeByHash"}:      true,
		// The sandbox edge needs the originating identity session before a visitor's
		// actor exists, so logout revokes the session on the custom website as well.
		{Path: "platform/queries.memql", Name: "siteSandboxSessionByDigest"}:     true,
		{Path: "platform/queries.memql", Name: "siteAccessSessionByToken"}:       true,
		{Path: "platform/queries.memql", Name: "siteAccessSessionLatestForCode"}: true,
		// A workflow has no person to read as, and only a deploy may name who answers for it.
		{Path: "platform/queries.memql", Name: "packagesShippingDslDomain"}:  true,
		{Path: "platform/mutations.memql", Name: "recordPackageDslDeployer"}: true,

		// The per-account front door (epic memql#5168). Every write on a door's
		// walk is the reconciler's: what a client-reachable one would buy is the
		// ability to declare a door live without its three hostnames ever having
		// pointed here, which is traffic resolved through a certificate that does
		// not exist. Each construct's own doc carries the specific argument.
		{Path: "platform/mutations.memql", Name: "createAccountFrontDoor"}:                true,
		{Path: "platform/mutations.memql", Name: "recordAccountFrontDoorCheck"}:           true,
		{Path: "platform/mutations.memql", Name: "markAccountFrontDoorVerified"}:          true,
		{Path: "platform/mutations.memql", Name: "recordAccountFrontDoorIssuingProgress"}: true,
		{Path: "platform/mutations.memql", Name: "recordAccountFrontDoorIssuanceFailure"}: true,
		{Path: "platform/mutations.memql", Name: "markAccountFrontDoorLive"}:              true,
		{Path: "platform/mutations.memql", Name: "requestAccountFrontDoorRemoval"}:        true,
		{Path: "platform/mutations.memql", Name: "markAccountFrontDoorRemoved"}:           true,
		{Path: "platform/mutations.memql", Name: "recordAccountFrontDoorRemovalFailure"}:  true,
		{Path: "platform/mutations.memql", Name: "recordAccountFrontDoorDrift"}:           true,
		// The account front door's work list. actor.userId scoping is not
		// available: the sweep runs from a scheduled automation under the
		// engine's own actor, where actor.userId names nobody, and scoping it to
		// one person would leave every other client's front door unreconciled.
		{Path: "accounts/queries.memql", Name: "accountsWithAReservedName"}: true,
		// epic memql#4794. The packages pipeline's writers, the D11 feeds'
		// single write, and the two status setters behind the D10 archive
		// capabilities. They divide into two arguments and neither is
		// "caller-scoping was inconvenient".
		//
		// THE PIPELINE WRITERS -- openPackageDeployment, advance..., record...
		// Report, close..., recordPackageDeployedVersion, recordPackageName,
		// recordSitePackageOrigin -- run where THERE IS NO CALLER. A deploy
		// advances by stage handoffs across nodes, so actor.userId is empty on
		// the very path that has to write, and a caller-scoped form would open
		// a timeline nothing could advance. What keeps those rows visible to
		// the right people is not scoping but ownerUserId, copied off a
		// package row the STARTING caller had already read under their own
		// actor -- so it can never name a user that caller could not act as.
		// Separately, the thing worth preventing here is not cross-user reach
		// at all: it is a caller asserting "this deploy succeeded", or writing
		// a clean analysis report, about a package they genuinely own.
		// Caller-scoping bounds whose rows are touched, not what may be
		// claimed about them.
		//
		// THE TWO STATUS SETTERS -- setPackageStatus, setSiteStatus -- are the
		// clearest case, because the caller DOES own the row. Scoping them
		// would admit precisely the call D10 refuses: archiving without the
		// typed-name confirmation, and without the check that no deployable is
		// still serving. Both are conditions on the row's state rather than on
		// who is asking, so the capability that can evaluate them
		// (integration.packages) is the only caller, and this annotation is
		// what makes it the only one.
		//
		// recordPackageUpstreamVersion is the D11 feeds' whole write surface.
		// Its two legitimate callers are a scheduled automation with nobody
		// attached and the inbound webhook receiver, where the "caller" is
		// GitHub -- scoping refuses both and still permits the claim worth
		// refusing.
		{Path: "platform/mutations.memql", Name: "setPackageStatus"}:             true,
		{Path: "platform/mutations.memql", Name: "setSiteStatus"}:                true,
		{Path: "platform/mutations.memql", Name: "recordPackageDeployedVersion"}: true,
		{Path: "platform/mutations.memql", Name: "recordPackageName"}:            true,
		{Path: "platform/mutations.memql", Name: "recordPackageUpstreamVersion"}: true,
		// recordPackageDeployables is the PIPELINE's reading of the tree, and
		// it is a pipeline writer for the reason the ones above are: it runs
		// during a deploy, where actor.userId is empty on the path that has to
		// write. What it records is what the manifest DECLARES, and the OS
		// offers that list as "apps you can still deploy" -- so a
		// client-reachable form would let somebody invent deployables no
		// manifest contains and have the console offer to deploy them.
		// Caller-scoping does not address that either: the claim worth
		// refusing is about the CONTENTS of a package the caller already owns.
		{Path: "platform/mutations.memql", Name: "recordPackageDeployables"}: true,
		// recordPackageDslDomains is the deploy's and the rollback's record of
		// which DSL domains a source ships (design record 2026-10-29, D5), kept
		// apart from the analysis's write above because WHEN it is written is
		// what it protects. It is a pipeline writer for the same reason: it runs
		// where actor.userId is empty. And what it records is what the bff
		// compares an access gate's domain with, so a client-reachable form would
		// let somebody make a package own a domain it does not ship. Caller-
		// scoping does not address that either: the claim worth refusing is about
		// the CONTENTS of a package the caller already owns.
		{Path: "platform/mutations.memql", Name: "recordPackageDslDomains"}:       true,
		{Path: "platform/mutations.memql", Name: "openPackageDeployment"}:         true,
		{Path: "platform/mutations.memql", Name: "advancePackageDeployment"}:      true,
		{Path: "platform/mutations.memql", Name: "recordPackageDeploymentReport"}: true,
		{Path: "platform/mutations.memql", Name: "recordPackageDeploymentScope"}:  true,
		// Confirmation first resolves the caller-visible package and parked
		// run under the shared per-package opening gate, then checks the saved
		// report/snapshot and cancellation before this internal journal claim.
		// actor.userId scoping cannot replace those checks: even the owner must
		// not assign a runner/heartbeat or move their own run out of
		// awaiting_confirm without native admission. Keep the public confirm
		// capability as the entry point and this write off the client wire.
		{Path: "platform/mutations.memql", Name: "claimPackageDeploymentConfirmation"}: true,
		{Path: "platform/mutations.memql", Name: "closePackageDeployment"}:             true,
		// epic memql#4900. Two more writes about a RUN rather than about a
		// person, and neither is caller-scopable for the reason the four
		// above are not: the value is a claim about what a node did.
		// heartbeatPackageDeployment says a node is still alive, which only
		// that node can know and which the abandoned sweep reads as evidence;
		// abandonPackageDeployment is the sweep's own close, running on a
		// schedule with nobody attached and across every owner, so a
		// self-scoped filter would refuse every row it exists to close.
		{Path: "platform/mutations.memql", Name: "heartbeatPackageDeployment"}: true,
		{Path: "platform/mutations.memql", Name: "abandonPackageDeployment"}:   true,
		// epic memql#4937. requestPackageDeploymentCancel FLAGS a run and ends
		// nothing -- the node running it closes the row at its next stage
		// boundary. Caller-scoping is not the fix, and for a sharper reason
		// than the two above: the capability packageCancelDeployment resolves
		// the deployment through the OWNER-SCOPED read first, so a caller who
		// cannot see the run is already refused by name before this is
		// reached. What @serverOnly adds over that is the WIRE -- the two
		// refusals a person can actually hit (the run is terminal, or it has
		// started rolling) are decisions about OTHER fields that a mutation
		// body cannot make, so a client-reachable form would let somebody flag
		// a run whose stage nothing had checked.
		{Path: "platform/mutations.memql", Name: "requestPackageDeploymentCancel"}: true,
		{Path: "platform/mutations.memql", Name: "recordSitePackageOrigin"}:        true,
		// epic memql#4885 (D10). Personal source credentials: the two engine
		// writes and the ONE read that returns ciphertext. None is a case of
		// "caller-scoping was inconvenient" -- all three are already
		// owner-scoped, and a scoped form would admit exactly the calls being
		// refused.
		//
		// createSourceCredential writes a SEALED value. The row is genuinely
		// the caller's (ownerUserId is stamped from actor.userId), so
		// caller-scoping bounds nothing here; what has to be withheld is the
		// ability to supply `encryptedValue` and `fingerprint` at all. Only
		// the Go frame that ran secret.Encrypt under MEMQL_MASTER_KEY can vouch
		// for that ciphertext -- a browser-composed one would read as a
		// configured credential and unseal to nothing, or to whatever the
		// browser chose -- so the sourceCredentialCreate capability is the one
		// way in, and it reaches this mutation under stamped internal origin
		// WITH the caller's own actor.
		//
		// touchSourceCredential is the ENGINE's own account of a fetch:
		// `lastUsedAt` says the fetcher or the poll unsealed the credential,
		// and a person stamping it on their own row would be equally wrong
		// and equally unscoped away. The poll also runs on a schedule with
		// nobody attached, where a self-scoped filter would refuse the only
		// legitimate caller.
		//
		// sourceCredentialSealedById is the read that RETURNS CIPHERTEXT. It
		// is owner-scoped already, and deliberately carries no cluster-owner
		// branch; what @serverOnly withholds is the wire -- a client-callable
		// projection of `encryptedValue` is a ciphertext oracle even for the
		// row's own owner, and nothing a person does needs it: decryption
		// happens only inside a fetch, under the package owner's actor.
		{Path: "platform/mutations.memql", Name: "createSourceCredential"}:   true,
		{Path: "platform/mutations.memql", Name: "touchSourceCredential"}:    true,
		{Path: "platform/queries.memql", Name: "sourceCredentialSealedById"}: true,
		// epic memql#4912. The GitHub App grant's six writes and reads, and
		// NOT ONE of them is caller-scoping avoided -- every filter here is
		// already owner-scoped, and createGithubAppGrant stamps the owner from
		// actor.userId. What @serverOnly withholds is the WIRE, for two
		// distinct reasons.
		//
		// The four writes all land SEALED CIPHERTEXT. Only the Go frame that
		// ran secret.Encrypt under MEMQL_MASTER_KEY can vouch for an
		// `encryptedValue` or a `refreshToken`, and that key exists on nodes
		// and must never exist on a laptop; a client-supplied one would be a
		// row that reads as connected and unseals to whatever the client
		// chose. refreshGithubAppGrantToken and recordGithubAppInstallations
		// add the touchSourceCredential argument on top: both are claims about
		// what the ENGINE observed, and the poll that makes them runs on a
		// schedule with nobody attached, so a self-scoped filter would refuse
		// the one path that legitimately calls them.
		//
		// The two reads carry sourceCredentialSealed, which projects both
		// sealed fields -- so they are the ciphertext oracle
		// sourceCredentialSealedById already argues against, and nothing a
		// person does needs them: a grant is unsealed only inside a fetch, a
		// poll, a probe or the connect callback, into a local that dies with
		// the call.
		// Personal installation bindings are verified facts, not arbitrary owned
		// data. actor.userId cannot prove live grant/install membership or derive
		// provider identity; record is reached only after GitHub verification.
		// Removal likewise requires the separate execute Sources capability;
		// owning a row plus generic data update is insufficient for that action.
		{Path: "platform/mutations.memql", Name: "recordSourceConnection"}:       true,
		{Path: "platform/mutations.memql", Name: "removeSourceConnection"}:       true,
		{Path: "platform/mutations.memql", Name: "createGithubAppGrant"}:         true,
		{Path: "platform/mutations.memql", Name: "updateGithubAppGrant"}:         true,
		{Path: "platform/mutations.memql", Name: "refreshGithubAppGrantToken"}:   true,
		{Path: "platform/mutations.memql", Name: "recordGithubAppInstallations"}: true,
		{Path: "platform/queries.memql", Name: "githubAppGrantByExternalId"}:     true,
		{Path: "platform/queries.memql", Name: "githubAppGrantForCaller"}:        true,
		// epic memql#5137, D6. The two writes of the embedder binding, and
		// caller-scoping is not the fix for either because THERE IS NO ACTOR TO
		// SCOPE TO: the embedder is a property of the deployment -- one binding,
		// one vector space, everybody's rows in it. A per-user binding is not a
		// narrower version of this feature but an incoherent one, two users
		// embedding into two geometries with `similarTo` comparing across them.
		//
		// activateEmbedderBinding carries a second argument of its own. It is
		// the LAST step of a cluster's first binding -- probe the model for its
		// width, create its table, record the plan, activate -- and a
		// caller-reachable mutation would let somebody take it alone: every
		// search and every writer would then follow a model nobody checked,
		// into a table that may not exist. A change of model is a switch, and
		// only the memory index job finishes one (flipEmbedderBinding, below).
		{Path: "platform/mutations.memql", Name: "recordEmbedderBindingPlan"}: true,
		{Path: "platform/mutations.memql", Name: "activateEmbedderBinding"}:   true,
		// The memory-search switch's writes (design record 2026-11-23), for the
		// same reason and three of their own. flipEmbedderBinding is a switch's
		// last step and would, reachable alone, put every search on a half-built
		// index. setEmbedderBindingChoice names the INDEXER, whose machines embed
		// every person's items and searches: a caller-reachable write would route
		// the whole cluster's memory text to machines of the caller's choosing.
		// recordRetiredEmbedder dates an index for the daily cleanup to drop.
		{Path: "platform/mutations.memql", Name: "flipEmbedderBinding"}:      true,
		{Path: "platform/mutations.memql", Name: "setEmbedderBindingChoice"}: true,
		{Path: "platform/mutations.memql", Name: "recordRetiredEmbedder"}:    true,
		// The memory index job's run rows. A caller-reachable write could start
		// a switch nobody chose, name an indexer whose machines would then
		// receive every person's memory text, or mark an unfinished rebuild
		// ready to flip; only the job and the owner's builtins write it.
		{Path: "platform/mutations.memql", Name: "recordMemoryIndexRun"}: true,
		// memql#4270 / memql#4606 / memql#4601. The four writes of the
		// user-invitation lifecycle, and none is caller-scopable for the same
		// underlying reason: the row is not the caller's.
		//
		// createUserInvitation mints a credential for somebody who has no
		// account yet -- there is no ownership relation to filter on, and
		// actor.userId scoping would say "you may invite yourself". The real
		// decision is a ROLE question plus the cluster's REGISTRATION POLICY
		// (domain_restricted must match the allowlist; under open the link is
		// a courtesy), and the policy is not on the row, so it cannot be a
		// filter over it.
		//
		// revokeUserInvitation COULD be filtered on inviterId -- the field is
		// right there -- but that is the wrong policy: it would mean only the
		// original inviter may revoke, and the case revocation exists for is
		// an admin sending a link to the wrong address and an owner killing
		// it. Both take the owner/admin gate in adminops instead, one audited
		// event per call, refusals included.
		//
		// markUserInvitationAccepted is the third, and its argument is the
		// REDEMPTION side's rather than the admin side's. It runs before the
		// caller is authenticated -- it is a step of creating the account, not
		// something a signed-in person does -- so actor.userId is empty for
		// every legitimate caller and a self-scoped filter would match zero
		// rows for the only caller that ever runs it. The row's two user
		// pointers do not help either: inviterId names the wrong person, and
		// inviteeId is the field this write SETS, so a filter over it would
		// test the value being written. What authorizes it is possession of
		// the token, matched against tokenHash on the resolve path before it
		// runs. On the wire it would be a burn primitive against every
		// outstanding invitation on the cluster, because burning one is
		// exactly what it does -- that is the whole point of the write.
		// bindUserInvitation is the fourth, and on the wire it is the sharpest
		// of them: it writes a caller-supplied DIGEST that decides which
		// browser may accept. That is createGuestInvitation's
		// credential-forging shape rather than a new one, and no actor filter
		// reaches it -- the caller who must be refused is an ordinary
		// authenticated user, who satisfies any self-scoped test while binding
		// an invitation they merely know the id of to a cookie they hold. The
		// honest caller cannot be scoped either, for the reason above it: the
		// toucher of a /join link has not authenticated yet. The no-overwrite
		// rule that makes the binding worth anything is not expressible in a
		// mutation body at all -- no predicate, no filter, and update() is a
		// read-merge-write -- so it lives in Store.BindUserInvitation, inside
		// the advisory-lock critical section magic_link_gate.go provides.
		//
		// recordUserInvitationDelivery (memql#4587) is the fifth, and its
		// argument is a different shape from the four above: ownership is not
		// what is at stake. Caller-scoping restricts WHOSE rows may be written;
		// it cannot restrict WHAT may be claimed about them, and the value here
		// is a claim about the SERVER'S OWN I/O -- whether a mail provider
		// accepted the message. An operator scoped to their own invitations
		// could still stamp `sent` on one nobody sent, which would make the
		// pending list lie in exactly the direction the field exists to stop:
		// memql#4583 stayed invisible for its whole life precisely because a
		// never-delivered invitation read as a delivered one. There is also no
		// caller to scope TO -- the identity node writes this under internal
		// origin, immediately after the send it just attempted.
		// memql#4611. createOidcIdentity writes the (issuer, subject) pair that
		// makes a federated sign-in land on an existing user row, and
		// caller-scoping is not the fix because ownership is not what is at
		// stake -- the danger is the CONTENT of the link, not whose row gains
		// it. A client that could write credentials.subject for itself could
		// claim any upstream identity it liked, and the next federated sign-in
		// as that subject would resolve to the row that claimed it: account
		// takeover through a WRITE rather than through a sign-in. The pair may
		// only be written by the code that VERIFIED an id token carrying it,
		// and at that moment there is no caller to scope to -- the person has
		// not been admitted yet.
		{Path: "identity/mutations.memql", Name: "createOidcIdentity"}: true,
		// Review stamps the authenticated actor and serializes an invitation mint.
		// A caller-scoped mutation cannot provide that cross-replica coordination;
		// the gated identity-admin operation owns both writes and delivery.
		{Path: "identity/mutations.memql", Name: "approveAccessRequest"}:         true,
		{Path: "identity/mutations.memql", Name: "rejectAccessRequest"}:          true,
		{Path: "identity/mutations.memql", Name: "createUserInvitation"}:         true,
		{Path: "identity/mutations.memql", Name: "recordUserInvitationDelivery"}: true,
		{Path: "identity/mutations.memql", Name: "bindUserInvitation"}:           true,
		{Path: "identity/mutations.memql", Name: "markUserInvitationAccepted"}:   true,
		{Path: "identity/mutations.memql", Name: "revokeUserInvitation"}:         true,
		// memql#2991. Caller-scoping is not merely hard here, it is
		// INEXPRESSIBLE: `update { id: args.userId; args.payload }` relates the
		// target to nothing, and no mutation in the tree carries a filter --
		// the grammar has no way to say "and the row is mine". An owner
		// predicate on the update's row selection is memql#2803 Phase 5.
		//
		// Meanwhile the row holds the caller's own cluster-wide `role`, which
		// is a plain settable enum, and a payload SPLAT names no fields so
		// validateMutationCallerArgs cannot see it. Every legitimate caller is
		// Go that has authorized the write first: the identity admin surface
		// (component/identity/adminops), behind its owner/admin gate, and role
		// testing (component/identity/roletest), which renames its own test
		// persona with a payload of displayName alone after the operator's
		// gates -- so origin gating puts the boundary where the authorization
		// already lives.
		{Path: "identity/mutations.memql", Name: "updateUser"}: true,
		// memql#2987, the node-token trio. All three were @public while
		// projecting identityFull -- which includes `credentials` -- and
		// nodeTokenIdentities had NO filter at all, so one unparameterised call
		// returned every node credential in the cluster to any authenticated
		// caller. @public enforces nothing; it only suppressed the classifier.
		//
		// Caller-scoping here does not merely fail, it names nobody: a
		// node_token row belongs to a cluster NODE, and its `userId` is the
		// synthetic bootstrap user the mint ran as, never a reader's id. So
		// `userId==actor.userId` returns zero rows for every real caller -- the
		// human admin on /admin/tokens, and the bootstrap handler, which has no
		// resolved actor at all because it runs BEFORE the node has an identity.
		// Origin is the only boundary that exists.
		//
		// Every caller is component/identity/store.go, allowlisted in
		// call_origin_conformance_test.go as server-initiated, so the internal
		// stamp these now require is legitimate rather than the request-derived
		// stamp refuted on memql#2989.
		{Path: "identity/queries.memql", Name: "nodeTokenIdentityByBinding"}: true,
		{Path: "identity/queries.memql", Name: "nodeTokenIdentities"}:        true,
		{Path: "identity/queries.memql", Name: "nodeTokenIdentityById"}:      true,
		// memql#4111, same argument as the node-token trio above and for the
		// same structural reason: this is read by an AUTH INTERCEPTOR, before
		// any actor exists. The caller is the voice-agent revocation gate
		// (component/grpc/voice_agent_revocation.go, via
		// component/identity/store.go's LookupVoiceAgentTokenIdentityById),
		// deciding whether a class="voice_agent" credential's identity row has
		// been soft-deleted. Caller-scoping is not merely inconvenient here --
		// there is provably no caller to scope to, since the question being
		// asked IS "may this bearer become a caller at all". `userId` on a
		// voice_agent_token row is the synthetic minting user, so
		// userId==actor.userId would match zero rows for every real request and
		// fail the credential open.
		// memql#3063. The item memql#2987 deferred and then closed: same shape
		// as the trio above -- caller-supplied id, no actor check, identityFull
		// projecting `credentials` (keyHash, registeredBy, lastSeenAt,
		// lastConnectedFromIP) -- so it was on the wire for any authenticated
		// caller who guessed a userId. Narrowing the projection was not
		// available (the Go parser reads the nested credentials struct and a
		// shape keys paths by their terminal segment), and userId==actor.userId
		// was not either (the revoke ownership check runs under
		// contextWithSystemActor). Its only caller is
		// component/identity/workertoken. That package is allowlisted in
		// call_origin_conformance_test.go NOT for pat's reason (server-initiated)
		// but as a request-derived exception whose precondition -- the userId is
		// always the authenticated caller's subject -- is asserted by
		// component/grpc/worker_token_caller_scope_test.go. See that entry.
		{Path: "identity/queries.memql", Name: "workerTokensForUser"}: true,
		// memql#3209. The row set behind the in-process agent registry
		// (component/memql/agents.go LoadFromRows). Caller-scoping is circular
		// in the #2800 sense: the registry is a process-wide catalog built ONCE
		// at startup under the seed materializer's system actor, so at the only
		// moment this query runs there is no requesting user for actor.userId to
		// name -- the filter would evaluate against an empty actor, return zero
		// rows, and silently disable every specialist.
		//
		// It is @serverOnly rather than merely unscoped because agentFull
		// projects `systemPrompt`: an unscoped catalog read of every user's
		// persona is admissible inside the server and not admissible on the
		// generated client SDK.
		//
		// Its sibling allAgents stays on the wire, paged and classified as
		// before -- this is an ADDITIONAL complete read, not a widening of that
		// one. Sole caller: component/memql/agents.go, which stamps
		// auth.ContextWithInternalOrigin.
		{Path: "agents/queries.memql", Name: "agentsForRegistry"}: true,
		// memql#3591. The credential read behind Store.HasClaimedOwner, which
		// answers "has this cluster's owner ever authenticated" during identity
		// boot. Caller-scoping is circular in the #2800 sense and in the same
		// window as activeUsers above: there is no requesting user at that
		// moment, so `userId==actor.userId` would match zero rows and report
		// every claimed cluster as unclaimed.
		//
		// The question exists because the env bootstrap now writes the owner USER
		// row -- so a passkey-enrolment link can be minted for a named owner --
		// and a row written that way is not a claim. The auto-bootstrap guard
		// therefore asks about CREDENTIALS rather than rows.
		//
		// @serverOnly rather than merely unscoped because the filter keys on a
		// caller-supplied userId with no caller check: on the wire it would let
		// any authenticated client enumerate how recoverable somebody else's
		// account is. Its self-scoped twin signInIdentitiesForSelf stays on the
		// wire and is unchanged. Callers: component/identity/store.go and
		// bootstrap_recovery.go, both stamping auth.ContextWithInternalOrigin.
		// The includeHistory option admits revoked/OIDC credentials only for
		// first-passkey eligibility; existing callers retain active routes.
		{Path: "identity/queries.memql", Name: "signInIdentitiesForUser"}: true,
		// memql#3716. The write that grants an OAuth client credentialed CORS
		// access to identity's cookie-bearing auth endpoints.
		//
		// actor.userId scoping does not merely fail here, it names NOBODY: a
		// v1:identity:oauthClient row has no owning user at all. It is minted by
		// an unauthenticated stranger at POST /register (RFC 7591 dynamic client
		// registration), so there is no owner field for actor.userId to be
		// compared against and a self-scoped filter would match zero rows for
		// every caller -- including the owner or admin the surface exists for.
		//
		// Which leaves the shape memql#2991 found on updateUser: a
		// caller-supplied target id plus a caller-supplied value, on a field
		// that decides who may read authenticated responses cross-origin.
		// Client-reachable, any authenticated writer could grant their own
		// origin over the ordinary mutation surface and the owner/admin gate in
		// component/identity/adminops would be decorative. Its one caller is
		// that package, which authorizes first and then stamps internal origin
		// (asserted behaviourally by adminops/cors_test.go's
		// TestSetCORSOriginsStampsInternalOrigin, so the gate cannot break the
		// surface it protects).
		{Path: "identity/mutations.memql", Name: "setOAuthClientCORSOrigins"}: true,

		// memql#3964 -- the owner recovery key, the whole break-glass surface.
		//
		// These five share ONE argument, and it is the argument the enrolment
		// token already records: caller-scoping here is not merely unhelpful,
		// it is circular. The recovery key exists precisely for an owner who
		// has lost every sign-in route, so the actor is EMPTY at the moment
		// these run. `userId==actor.userId` would compare the row's owner
		// against "" and match nothing -- which does not present as an error,
		// it presents as a break-glass credential that reports "invalid"
		// forever. That failure is invisible until the one day it matters,
		// which is the worst possible time to discover it.
		//
		// @serverOnly rather than only an undeclared tier, because there is a
		// second thing to say: no CLIENT has any business on this surface at
		// all. Barring it from the generated SDK means a browser cannot
		// enumerate recovery keys, cannot deactivate one, and cannot present a
		// keyHash it guessed. The redeem path reaches recoveryKeyByHash from
		// identity's own HTTP handler, after the per-IP limiter, having hashed
		// a bearer the caller proved possession of; the row id every write
		// below uses is resolved by that handler from the verified hash and is
		// never taken from a caller argument.
		//
		// activeRecoveryKeys and claimRecoveryKey have no human actor for a
		// different reason again: their callers are the identity node's own
		// boot-time mint invariant (memql#3965) and `memql recovery-key claim`
		// running inside the pod, both under the system actor.
		{Path: "identity/queries.memql", Name: "recoveryKeyByHash"}:           true,
		{Path: "identity/queries.memql", Name: "activeRecoveryKeys"}:          true,
		{Path: "identity/mutations.memql", Name: "createRecoveryKeyIdentity"}: true,
		{Path: "identity/mutations.memql", Name: "claimRecoveryKey"}:          true,
		{Path: "identity/mutations.memql", Name: "redeemRecoveryKey"}:         true,
		{Path: "identity/mutations.memql", Name: "deactivateRecoveryKey"}:     true,
		// memql#4258. The guest-invitation write path, declared for the first
		// time -- component/grpc/guest_handlers.go named all five and no .memql
		// file declared any of them, so every guest-invite write failed at
		// execute on a cluster running the embedded tree.
		//
		// Caller-scoping is not merely hard here, it names the wrong person on
		// three of the five and is impossible on the other two.
		//
		// All four invitation mutations write `tokenHash`, which IS the
		// credential: the guest-auth interceptor admits
		// `Authorization: Guest <token>` by hashing the presented bearer and
		// matching this column. On the wire, createGuestInvitation is a
		// credential-FORGING primitive -- any authenticated caller could mint a
		// row carrying a digest they chose and then present its preimage. No
		// actor filter fixes that, because the caller legitimately IS an
		// authenticated user; what gates the write is the inviter's
		// relationship to the SPACE, which is not a field on this concept.
		//
		// The two redemption-side ones cannot be caller-scoped at all: the
		// actor is the GUEST, who by definition has no v1:identity:user row for
		// actor.userId to name (the accept path runs under
		// contextWithSystemActor for exactly that reason). A self-scoped filter
		// would match zero rows for the only caller that ever runs them.
		//
		// Scoping to `inviterId` -- the one plausible filter -- is the wrong
		// POLICY rather than an unavailable one, and revokeUserInvitation right
		// beside them records the same finding: it would mean only the original
		// inviter can cancel, and the case cancellation exists for is precisely
		// the one where that is wrong.
		//
		// The authorization is real and it is upstream: the handlers resolve
		// the invitation, check status and expiry, and verify the caller before
		// any of these run. The boundary therefore sits where the authorization
		// already lives -- the argument setOAuthClientCORSOrigins makes above.
		// The chunked-upload session writes (memql#4782). NOT the
		// caller-has-no-user-row shape above: ownerUserId IS stamped from
		// actor.userId, and actor-scoping is fully in place. What a caller
		// must never author is blobPath -- a storage path composed
		// server-side from the verified actor and the engine-minted fileId,
		// where a forged value would point the complete step at ANOTHER
		// user's bytes -- and status, whose 'open' stamp is what stops a
		// completed session being re-opened and completed twice. The quota
		// and provenance checks also run in the handler BEFORE the create,
		// so a session row's existence implies both passed; client-reachable
		// versions would make every one of those gates optional.
		{Path: "library/mutations.memql", Name: "createUploadSession"}:   true,
		{Path: "library/mutations.memql", Name: "completeUploadSession"}: true,
		// The Materializer's three writers (epic memql#4977). The same
		// asset as the two pairs above and again not a caller-scoping
		// question: ownerUserId is stamped from actor.userId on all three,
		// so a caller can only ever reach their own rows, and the composite
		// owner tier decides which those are.
		//
		// What a caller must never author is the RECORD ITSELF.
		// `provenanceEmbedded` and `modelsUsed` on a composition ARE the
		// provenance -- the whole reason this concept exists is to say
		// truthfully what a file was made from and which models touched it
		// -- so a client-reachable version would be a provenance record its
		// own subject could write, which is a record that says nothing. The
		// same argument one concept along for `recordComposeRecipeRun`:
		// `runCount` and `lastRunAt` are the evidence a recipe works, read
		// by somebody deciding whether to trust one with a client's report.
		//
		// `createComposition` is the third and its argument is narrower: a
		// composition row is a claim that a materialization HAPPENED, and
		// its goalId, runId and resolved sources are facts only the
		// executor holds. A browser could write one perfectly, own it
		// perfectly, and be recording a run nothing ever performed.
		{Path: "compose/mutations.memql", Name: "createComposition"}:      true,
		{Path: "compose/mutations.memql", Name: "updateCompositionState"}: true,
		{Path: "compose/mutations.memql", Name: "recordComposeRecipeRun"}: true,
		// Recovery consumes the engine-validated request and captured source
		// payloads. Owning the input via actor.userId does not authorize a
		// browser to replace that execution authority after acceptance.
		{Path: "compose/mutations.memql", Name: "createCompositionInput"}: true,
		// The captured render recipe is execution evidence, not owner-authored
		// content. Caller scoping cannot prevent forged recovery provenance.
		{Path: "compose/mutations.memql", Name: "saveCompositionRecipe"}: true,
		// The file-version supersede pair (epic memql#4806, design D10) --
		// the same asset as the session pair above, one concept along.
		// actor-scoping is again fully in place and again not the question:
		// ownerUserId is stamped from actor.userId on both, and the target
		// file was resolved under that same actor before a byte moved. What
		// a caller must never author is blobUrl, the storage path a version
		// row carries -- a forged one would name another user's object and
		// GET /artifacts/{id}/content?version={n} would stream it. The head
		// mutation additionally stamps status 'analyzing' rather than
		// 'stored', which is what keeps a supersede from re-firing
		// indexFileOnCreate and wiping the artifact's labels (the memql#4288
		// hazard reached through the promotion path); a client-reachable
		// version would put that back in a caller's hands.
		{Path: "library/mutations.memql", Name: "createLibraryFileVersion"}: true,
		{Path: "library/mutations.memql", Name: "supersedeLibraryFileHead"}: true,
		// The HEAD row's create, on the same asset: blobUrl is the storage
		// path every reader of the file streams with the node's credential,
		// and while this was client-reachable any signed-in caller could
		// write a file row of their own naming another user's object and
		// read it back through GET /artifacts/{id}/content. actor-scoping
		// was already in place and was never the question -- the row was the
		// caller's; the bytes were not. Its writers reach it through
		// component/server/libraryfile, which refuses a key outside the
		// actor's own library/{owner}/ prefix before stamping.
		{Path: "library/mutations.memql", Name: "createLibraryFile"}: true,

		// Ownership does not attest storage: only the internal finalizer may
		// record the durable journal's verified bytes and reserved file id.
		// An actor.userId filter alone would let an owner forge that evidence.
		{Path: "library/mutations.memql", Name: "recordStoredPipelineFile"}: true,
		// The image adapter verifies immutable bytes and actual source/model
		// provenance; actor.userId cannot attest either on a client's own row.
		{Path: "library/mutations.memql", Name: "recordPreparedLibraryImage"}: true,

		// File sharing (2026-11-18). Both concepts are @serverWritten. A
		// share is the caller's own row, but actor.userId cannot hold the
		// three bounds libraryShareFile does (one of four lifetimes, a
		// recipient the directory offers, a file the caller owns); a notice is
		// owned by the RECIPIENT, who must not be able to write one. Reached
		// only through integrations/library/sharestore, behind share.go.
		{Path: "library/mutations.memql", Name: "putLibraryShare"}:       true,
		{Path: "library/mutations.memql", Name: "endLibraryShare"}:       true,
		{Path: "library/mutations.memql", Name: "putLibraryShareNotice"}: true,
		{Path: "library/mutations.memql", Name: "endLibraryShareNotice"}: true,

		// Document history is authored only after a shared write lock, a fresh
		// owned-row read and a revision comparison. Even the document's owner
		// must not bypass those checks to forge version numbers or timestamps.
		{Path: "library/mutations.memql", Name: "appendDocumentVersion"}:        true,
		{Path: "library/mutations.memql", Name: "updateGeneratedOutputContent"}: true,

		// Feedback attests the source revision and actor after current artifact
		// authorization; direct writes could forge that attestation. These
		// reads borrow the backing owner only after the same current read gate.
		{Path: "library/mutations.memql", Name: "appendDocumentComment"}:     true,
		{Path: "library/queries.memql", Name: "documentCommentsForArtifact"}: true,
		{Path: "library/queries.memql", Name: "documentCommentById"}:         true,
		// Removal must verify original authorship and serialize with active
		// proposals; ownership alone cannot attest either invariant.
		{Path: "library/mutations.memql", Name: "removeDocumentAnnotation"}: true,
		{Path: "library/queries.memql", Name: "removedDocumentComments"}:    true,

		// actor.userId scoping would hide reviews applied by collaborators.
		// Library admits the artifact and backing row before the fixed system
		// audit read; only applied booleans leave the capability boundary.
		{Path: "work/queries.memql", Name: "workDocumentApprovedRevisions"}: true,

		// The nightly routing review (design record 2026-11-08-routing-review-apply):
		// the evidence fold raises it as the cluster, so NO person owns one and
		// actor.userId scoping would list it to nobody. The work integration
		// reads it under the system actor only after the caller passed the
		// routing-author check routingRuleSave applies (owner or developer).
		{Path: "work/queries.memql", Name: "workRoutingReviewsForCluster"}: true,
		{Path: "work/queries.memql", Name: "workRoutingReviewForCluster"}:  true,

		// Note reads borrow the backing owner only after artifact authorization.
		// actor.userId cannot attest the original caller under that authority;
		// only the integration may supply authorUserId, or a caller could ask
		// for another person's private annotations.
		{Path: "library/queries.memql", Name: "documentNotesForArtifact"}: true,

		// The provenance stamps (epic memql#5391, design D9). Caller-scoping is
		// not the fix here and the reason is unusual enough to be worth the
		// line: the party who would write a FALSE stamp is the row's own owner.
		// A person may legitimately own an artifact and still must not be able
		// to claim an app produced it, so actor.userId answers whose row it is
		// and not whether the claim on it is true. The session runner is the
		// only writer, at end, under borrowed authority.
		{Path: "library/mutations.memql", Name: "stampArtifactProvenance"}:    true,
		{Path: "library/mutations.memql", Name: "stampLibraryFileProvenance"}: true,
		// The membership half, in cognition because the SPACE is cognition's.
		// Same gate, different asset: `isGuest` is authorization-relevant, not
		// decoration, so a client-reachable version would let any authenticated
		// caller place a guest participant into any space by id and skip the
		// invitation entirely. It cannot be caller-scoped for the same reason
		// as its two redemption siblings -- the guest has no user row -- and it
		// exists separately from joinSpaceAsHuman precisely because that one
		// content-addresses the participant id on (space, user) and requires
		// the userId a guest does not have.
		// memql#4328. The two engine-internal halves of the authentication
		// ACTIVITY log, and neither is caller-scopable -- for opposite
		// reasons, which is why they are listed together.
		//
		// createAuthActivity records an authentication that ALREADY happened.
		// Every argument is an assertion about it: which session, which
		// credential, which token hash the rotation retired. The check that
		// belongs in front of it is "the identity service verified this
		// credential", which no filter over actor.userId can express -- and
		// caller-scoping it would be actively wrong, because the row's owner
		// is stamped from the actor the WRITER borrows (the session's user),
		// not from a requesting caller. A client-reachable version would let
		// anyone manufacture activity history, retiredTokenHash included,
		// which is the exact field reuse detection keys on.
		//
		// authActivityByRetiredHash is the reuse lookup (memql#4329). It runs
		// on the /auth/refresh path, which is UNAUTHENTICATED by construction
		// -- it is the request that mints the credential -- so at the moment
		// it runs there is no caller identity to scope to. Worse, scoping it
		// would defeat it: the question is "did ANY session retire this
		// hash", asked precisely because the presenter is not the person who
		// owns it. Exposing it to clients would hand out an oracle over other
		// people's tokens.
		{Path: "identity/mutations.memql", Name: "createAuthActivity"}:      true,
		{Path: "identity/queries.memql", Name: "authActivityByRetiredHash"}: true,
		// memql#4360. The three writes on a delegated app-session row, and the
		// argument they share is one this list has not carried before: the
		// caller IS the owner in every legitimate case, so caller-scoping does
		// not merely fail to help -- it admits exactly the write that must not
		// happen.
		//
		// createAppSession carries the WORKSPACE the consent card approved and
		// the label of the per-run back-channel credential. Scoping answers
		// "whose row is it", and the hazard is not whose: a legitimate owner
		// could open a session naming a directory nobody approved. Only the
		// server knows which workspace the card actually named.
		//
		// recordAppSessionProgress writes EVIDENCE -- the record a later
		// reader consults to answer what an agent did on somebody's computer.
		// The person best placed to edit it is its owner, including for the
		// run whose behaviour is the reason anyone is reading it. It is also
		// the SEQ ALLOCATOR two replicas share (epic memql#5396), so a
		// caller-reachable version could hand every step of somebody's
		// recording the same position and make the timeline unreadable. It
		// replaced appendAppSessionTranscript, which flushed the whole
		// transcript string onto the row.
		//
		// endAppSession carries `billing` and `usage`, which feed the plan's
		// spend rollup and the AI ledger. A client-reachable version would let
		// a caller declare their own run subscription-covered and its token
		// count zero, which is the one write that can make the dollar ceiling
		// stop working -- and again, the caller who benefits is the owner.
		{Path: "worker/mutations.memql", Name: "createAppSession"}:         true,
		{Path: "worker/mutations.memql", Name: "recordAppSessionProgress"}: true,
		{Path: "worker/mutations.memql", Name: "endAppSession"}:            true,
		// Both admit the owner, so owner scoping cannot enforce their write
		// protocol. Settings require validated weights/mode and an expected
		// revision; selection history requires the selector's fenced decision.
		{Path: "worker/mutations.memql", Name: "setWorkerAppRouting"}:      true,
		{Path: "worker/mutations.memql", Name: "recordWorkerAppSelection"}: true,
		// epic memql#5103, the model-pull trio. Same shape as the three
		// above, and the same reason caller-scoping is no help: the caller
		// IS the owner of their own machine, so a self-scoped filter admits
		// exactly these writes. What only the server knows is different in
		// each.
		//
		// createModelPull carries `targetNodeId`, which is the CLAIM: exactly
		// one agent replica acts on the row, the one whose own MEMQL_NODE_ID
		// it names, read off the registration the server resolved. A caller
		// who could write it could point a download at a node holding no
		// stream for the machine -- a pull that silently never happens.
		//
		// recordModelPullProgress and finishModelPull are a report about a
		// MACHINE, and only the replica holding that machine's stream has
		// heard from it. Anyone else writing them is describing a download
		// that is not happening -- on a surface a person is watching
		// precisely because they cannot see the machine. finishModelPull adds
		// `readvertised`, which is the difference between a model the cluster
		// can route to and one it will not see until the machine reconnects,
		// and a terminal status a later reader treats as settled.
		{Path: "worker/mutations.memql", Name: "createModelPull"}:         true,
		{Path: "worker/mutations.memql", Name: "recordModelPullProgress"}: true,

		// The probe's three writers (epic memql#5146), the pull's three with the
		// pull's reasoning. `targetNodeId` is the CLAIM -- exactly one replica
		// acts on the row, the one whose own id it names -- so a caller who
		// could write it could point somebody else's probe at a replica that
		// does not hold the machine, where it would sit at `requested` until the
		// sweep failed it. Caller-scoping does not help: the caller IS the
		// row's owner, so a self-scoped filter admits exactly this call, and
		// the hazard is that only the server knows which replica holds the
		// stream and only the executing replica knows how far the suite has
		// got.
		{Path: "worker/mutations.memql", Name: "createModelProbe"}:         true,
		{Path: "worker/mutations.memql", Name: "recordModelProbeProgress"}: true,
		{Path: "worker/mutations.memql", Name: "finishModelProbe"}:         true,
		{Path: "worker/mutations.memql", Name: "finishModelPull"}:          true,
		// A sign-in's two writers, with the pull's reasoning. Caller-scoping does not
		// help, because the caller IS the row's owner. createAppSignIn carries
		// `targetNodeId`, which only the server can read off the machine's row.
		// updateAppSignIn is a report from a machine that only the replica holding its
		// stream has heard, and its `url` is an address its owner is about to follow.
		{Path: "worker/mutations.memql", Name: "createAppSignIn"}: true,
		{Path: "worker/mutations.memql", Name: "updateAppSignIn"}: true,
		// epic memql#5327, finding M-2. setWorkerSharing writes the OWNER'S
		// half of a machine's sharing consent, and its own comment used to
		// assert that the write guard refuses any actor but the owner. It does
		// not: v1:worker:registration declares the composite
		// @rowAuthz(owner=..., clusterOwner) tier, which is the owned tier
		// with the admin gate ORed in, and rowauthz_write_guard.go grants the
		// cluster-owner escape on it -- so a cluster owner could lend hardware
		// they do not own, and un-lend hardware somebody else had lent.
		//
		// CALLER-SCOPING IS NOT THE FIX, and that is the argument this entry
		// exists to carry. The caller IS the owner on the legitimate path, so
		// a self-scoped filter admits exactly the call that is already allowed
		// and changes nothing about the one that is not. What is too wide is
		// the concept's TIER, and no filter in a mutation body can narrow a
		// tier. The builtin fleetSetSharing resolves the machine through the
		// caller's OWN machines -- the modelPullMachineFor precedent -- and is
		// this mutation's only renderer.
		{Path: "worker/mutations.memql", Name: "setWorkerSharing"}: true,
		// #6167: same registration-tier escape as model sharing. The native
		// builtins restrict consent to the enrolled owner; feature writes
		// additionally compare the settings revision and fence the row.
		{Path: "worker/mutations.memql", Name: "setWorkerWorkbenchSharing"}: true,
		{Path: "worker/mutations.memql", Name: "setWorkerOwnerFeatures"}:    true,
		// #6167: ownership cannot authorize an arbitrary machine or redirect
		// an established filesystem. Native dispatch reads consent and takes
		// an absence fence before creating the immutable binding.
		{Path: "workbench/mutations.memql", Name: "bindWorkbenchExecution"}: true,
		// Row ownership cannot establish current machine consent or authorize
		// a filesystem generation transition. The native lifecycle rechecks
		// run authority and, for renewal/recovery, machine consent; it validates
		// the transition and fences the exact row version before this write.
		{Path: "workbench/mutations.memql", Name: "advanceWorkbenchExecution"}: true,
		// Activity is measured by the stream holder. Owner scoping alone would
		// let a browser forge live counts without holding that stream.
		{Path: "worker/mutations.memql", Name: "updateWorkerSharingActivity"}: true,
		// epic memql#5327, design D2. revokeWorker is HALF AN ACT: removing a
		// machine is a registration revoke AND a credential revoke, and MemQL
		// OS rendered only this one -- so the row left routing while the token
		// stayed live, the machine kept its stream, and it could re-register.
		//
		// CALLER-SCOPING IS NOT THE FIX. The caller IS the owner on the
		// ordinary path, and a cluster owner offboarding somebody else's
		// machine is a legitimate call this row's composite tier already
		// admits -- so a self-scoped filter would both fail to close the hole
		// and take away an operator capability. What is wrong is that half the
		// act was reachable on its own. fleetRevokeMachine does both writes in
		// one call and is this mutation's only renderer.
		{Path: "worker/mutations.memql", Name: "revokeWorker"}: true,
		// epic memql#5327, design D5. Writes the SHA-256 of a plaintext its
		// caller minted one instant earlier and will hand to exactly one
		// machine over a live stream. A client-callable form would either
		// accept a hash somebody else chose -- a credential this cluster never
		// issued -- or mint one with no stream to deliver it on. actor.userId
		// scoping is beside the point twice over: the identity's owner IS the
		// caller on the only path that exists, and the hazard is that the
		// value being written is a secret only the server can have produced.
		{Path: "identity/mutations.memql", Name: "rotateWorkerTokenIdentity"}: true,
		// epic memql#5327, finding H-3. routerCallsOnMachine is the read
		// behind the sharing ledger: one machine's calls for one ISO week,
		// projecting the userId of each caller. Its ownership gate lived only
		// in the Go builtin -- the query's own comment said so -- while the
		// query itself sat on the wire, generated into both SDKs, over
		// v1:router:call, which declares @rowAuthz(public, requiresIdentity).
		// So any signed-in caller could ask it directly, for any registration
		// id, and read who had been running work on somebody else's hardware.
		//
		// CALLER-SCOPING CANNOT EXPRESS THE GATE. v1:router:call carries no
		// machine owner for an actor to be compared against, and the `userId`
		// on the row is the CALLER of each call rather than the owner of the
		// hardware -- so a self-scoped filter would answer "your own calls",
		// which is a different question and not the one the person who lent
		// the machine is asking. fleetSharingLedger proves ownership through
		// the caller's own machines first and stamps internal origin for this
		// one read.
		{Path: "router/queries.memql", Name: "routerCallsOnMachine"}: true,
		// Routes (design record 2026-10-18-routes). The router resolves a call
		// made under a person's route on whichever replica runs it, under the
		// maintenance principal, so the person is an argument the server
		// supplies; Auto's signals are how a source behaves across everyone;
		// the budget read is the person's spend, read where the actor is the
		// run's system principal. routeWrite is reached only through
		// routeSave/routeDelete, which validate every source first.
		{Path: "router/queries.memql", Name: "routeForOwner"}:         true,
		{Path: "router/queries.memql", Name: "routesOfOwner"}:         true,
		{Path: "router/queries.memql", Name: "routerCallsForSignals"}: true,
		{Path: "router/queries.memql", Name: "routerCallsForBudget"}:  true,
		{Path: "router/mutations.memql", Name: "routeWrite"}:          true,
		// epic memql#5327, designs D3 and D5. One worker-token identity by its
		// own id, for the two things a LIVE stream does with the credential
		// that admitted it: re-resolve it once a minute, and rotate it on
		// request. It projects identityFull, which carries the SHA-256 digest
		// and the last-connect IP.
		//
		// CALLER-SCOPING IS THE WRONG SHAPE, not merely insufficient. The
		// authenticated party on the only path that reaches this is a MACHINE,
		// whose subject is `worker:<identityId>` and not a user at all -- so a
		// filter over actor.userId matches nothing for the sole caller. What
		// makes the read safe is that there is NO USER ID TO SUPPLY: the
		// argument is a credential id the auth path resolved, so unlike
		// workerTokensForUser beside it there is nothing to enumerate.
		{Path: "identity/queries.memql", Name: "workerTokenIdentityById"}: true,
		// memql#4389. The connector's own writes, and the two halves of
		// the push channel. What they share is that the caller is a
		// CONNECTOR rather than a person, so actor.userId names nobody --
		// and each is a claim about the outside world that only the code
		// which talked to it can honestly make.
		//
		// queueComplianceJob / recordComplianceJob carry a Shopify
		// privacy request and its outcome. A client-callable queue would
		// let a caller schedule a purge of a merchant's whole mirror;
		// `done` is a claim that a legal obligation was met.
		//
		// reopenComplianceJob / extendComplianceJob record a SECOND
		// request on the job of the first: one opens a done erasure again
		// for both passes, the other adds the request's orders to a job
		// that is waiting. Both are the connector reacting to a verified
		// webhook. A client-callable reopen would take back a `done` and
		// schedule a purge again; a client-callable extend would name
		// another person's orders into somebody's erasure.
		//
		// setProductContentStatus records what the far end did with a
		// pushed row: `live` is a claim about Shopify's acceptance, and
		// only the drain worker that made the call can make it.
		//
		// markQuoteAccepted carries the Shopify draft-order GID the
		// connector created. A client-callable version would let a caller
		// assert an order that does not exist -- and the quote's whole
		// value is that its prices were locked into a real one.
		{Path: "shopify/overlay/mutations.memql", Name: "queueComplianceJob"}:  true,
		{Path: "shopify/overlay/mutations.memql", Name: "recordComplianceJob"}: true,
		{Path: "shopify/overlay/mutations.memql", Name: "reopenComplianceJob"}: true,
		{Path: "shopify/overlay/mutations.memql", Name: "extendComplianceJob"}: true,
		{Path: "commerce/mutations.memql", Name: "setProductContentStatus"}:    true,
		{Path: "commerce/mutations.memql", Name: "markQuoteAccepted"}:          true,
		// memql#5638, a store's uninstall and its reinstall. Each row is a
		// claim about what Shopify did, so the argument is the one above:
		// only the code that verified it can make it, and a store row has
		// no owner a filter could scope a caller to.
		//
		// markStoreUninstalled is the connector's answer to an app/uninstalled
		// the app's secret signed. Client-callable, it would take any store's
		// storefronts offline and drop its Admin grant.
		//
		// markStoreReconnected clears that, and a shop/redact purge, once
		// Connect Shopify's callback has verified the shop approved the app
		// again. Client-callable, it would erase the record of a purge or put
		// a disconnected store back online with a dead grant.
		//
		// markStoreConnected records when a connect Connect Shopify's callback
		// verified started the store's recording afresh. Client-callable, it
		// would let a caller move the clock the store's verdict measures a
		// late check from, and so hide one.
		//
		// markExternalConnectionDisconnected runs under the selection owner's
		// borrowed identity, so actor.userId scoping would pass; what it
		// asserts -- that the provider ended the grant -- is the verified
		// delivery's to say, never the person's.
		//
		// recordStoreHealth writes what the connector observed and decided
		// on: the verdict's record, the mark that a store's once-only erasure
		// work ran, the deliveries an uninstall arrived by. Its one caller is
		// the connector, after a pass that has no user. Client-callable, it
		// would let a caller silence a store's alert or mark erasure work
		// done that never ran.
		//
		// markStoreRedacted stamps a shop's erasure and pauses the store. Its
		// one caller is the privacy runner, after a purge it made and behind
		// the fence on the row it read before purging. A store has no owner a
		// filter could scope the stamp to; client-callable, it would let a
		// cluster owner or a developer pause any store and record an erasure
		// that never happened.
		{Path: "shopify/overlay/mutations.memql", Name: "markStoreUninstalled"}:        true,
		{Path: "shopify/overlay/mutations.memql", Name: "markStoreReconnected"}:        true,
		{Path: "shopify/overlay/mutations.memql", Name: "markStoreConnected"}:          true,
		{Path: "shopify/overlay/mutations.memql", Name: "markStoreRedacted"}:           true,
		{Path: "shopify/overlay/mutations.memql", Name: "recordStoreHealth"}:           true,
		{Path: "platform/mutations.memql", Name: "markExternalConnectionDisconnected"}: true,
		// epic memql#4434, the release-cut pair. One argument covers both, and it
		// is not "the caller is a machine" -- the caller here is a signed-in
		// OWNER, which is the shape this map usually refuses.
		//
		// What earns it is that each row asserts something the caller is not
		// entitled to SAY, and caller-scoping addresses a different question:
		//
		//   createReleaseCut's `requestedBy` is the authority the row carries.
		//   A mutation argument is whatever the caller typed, so a
		//   client-reachable create lets any owner write a colleague's name into
		//   the release history -- append-only, so uncorrectable. Scoping to
		//   actor.userId would assert the row belongs to the caller, which is
		//   true and beside the point: what must hold is that requestedBy IS the
		//   actor the Go owner wall admitted, and only that Go frame knows it.
		//
		//   updateReleaseCutStatus's `status` is a claim about a CONTAINER
		//   REGISTRY. images_available means a GHCR manifest was fetched, and
		//   the whole point of D5 is that the status is verified rather than
		//   assumed -- a client-callable version restores exactly the false
		//   green it exists to prevent. There is also nobody to scope to: the
		//   concept is clusterOwner-tier, so the row has no owner field.
		//
		// The gate that makes this safe is IN GO and runs first
		// (integrations/release: auth.IsOwner before any HTTP), pinned against a
		// real engine actor by owner_wall_test.go. The DSL half of the double
		// wall is `requiresOwner` on the releaseCuts query, which gates the READ
		// and by construction cannot gate a builtin.
		{Path: "cluster/mutations.memql", Name: "createReleaseCut"}:       true,
		{Path: "cluster/mutations.memql", Name: "updateReleaseCutStatus"}: true,

		// The scheduler must enumerate every owner's explicitly opted-in domain.
		// actor.userId scoping would omit other owners; the native refresh entry
		// refuses client origin and each opened goal retains its selected owner.
		{Path: "knowledge/queries.memql", Name: "knowledgeDomainsDueRefresh"}: true,
		// The freshness stamp that sweep reads. knowledgeDomain is on the public
		// tier, so a client-reachable stamp would let any signed-in caller move a
		// domain's refresh clock. Only the seed and train workflows' bounded
		// operations write it, stamping internal origin for that one write
		// (integrations/knowledge stampDomainSeeded, domain_stamp_db_test.go).
		{Path: "knowledge/mutations.memql", Name: "markKnowledgeDomainSeeded"}: true,

		// Indexers attest to verified source content and classifier receipts.
		// Caller-scoping prevents cross-owner writes but cannot prevent an
		// owner from forging sourceHash/content or model-written wording.
		{Path: "memory/conversation.memql", Name: "createConversationEvidence"}: true,
		{Path: "memory/acknowledgement.memql", Name: "saveWorkAcknowledgement"}: true,

		// THE WORK JOURNAL (work spine A1, design record
		// docs/superpowers/specs/2026-09-05-work-spine-design.md section D).
		// Fifteen constructs, and they earn the annotation twice over.
		//
		// The WRITES are the engine's testimony about its own execution. A
		// run row, a step receipt, a model-call record and an approval are
		// each a claim about what the platform DID, and resume, replay and
		// recall consume them as fact. A client-reachable insert is a forged
		// execution, and caller-scoping does not touch that: an
		// `ownerUserId==actor.userId` conjunct makes the forgery correctly
		// attributed and no less a forgery -- a caller could still mark
		// their own failed step `done`, or write a `served: journal`
		// model-call row that replay then hands to a model-free run.
		//
		// The READS are server-only for a mechanical reason rather than a
		// judgement. The journal writes under a SYNTHETIC cluster actor
		// (component/automations/journal.go), and
		// rowauthz_nonprincipal_owner.go blanks the owner such an actor
		// would stamp -- so these rows have a present-and-empty owner and
		// an actor.userId conjunct matches ZERO of them. Scoping the reads
		// would return an empty journal on exactly the runs resume exists
		// for, which is worse than refusing: resume would re-run completed
		// steps and call it a clean resume. Admission is the composite
		// tier's cluster-owner escape; WHO may resume is decided by the
		// caller's handler before LoadRunJournal runs.
		//
		// workRunsStoppedByLoops (memql#5384) is the same rows for the same
		// reason -- a refused run is a system run, owner present and empty --
		// plus one: a stop is a fact about the cluster's wiring, not about a
		// person, so there is nobody to scope it to. The automationLoopStops
		// builtin checks the caller's capability and then reads it as the
		// engine, projecting no payload into its reply.
		//
		// The person-facing reads of the same rows are NOT here, and that
		// is the check on this block: workGoalsForOwner and
		// workApprovalsForOwner are @actor and caller-scoped, because a
		// goal and a decision ARE somebody's.
		{Path: "work/queries.memql", Name: "workRunById"}:             true,
		{Path: "work/queries.memql", Name: "workStepsForRun"}:         true,
		{Path: "work/queries.memql", Name: "workRunsForAutomation"}:   true,
		{Path: "work/queries.memql", Name: "workModelCallsForRun"}:    true,
		{Path: "work/queries.memql", Name: "workObservationsForRun"}:  true,
		{Path: "work/queries.memql", Name: "workApprovalById"}:        true,
		{Path: "work/queries.memql", Name: "workRunsStoppedByLoops"}:  true,
		{Path: "work/mutations.memql", Name: "createWorkRun"}:         true,
		{Path: "work/mutations.memql", Name: "updateWorkRun"}:         true,
		{Path: "work/mutations.memql", Name: "createWorkStep"}:        true,
		{Path: "work/mutations.memql", Name: "updateWorkStep"}:        true,
		{Path: "work/mutations.memql", Name: "createWorkGoal"}:        true,
		{Path: "work/mutations.memql", Name: "updateWorkGoal"}:        true,
		{Path: "work/mutations.memql", Name: "createWorkModelCall"}:   true,
		{Path: "work/mutations.memql", Name: "createWorkObservation"}: true,
		{Path: "work/mutations.memql", Name: "createWorkApproval"}:    true,
		{Path: "work/mutations.memql", Name: "decideWorkApproval"}:    true,
		// Owner scoping cannot prove elapsed time or the saved execution.
		// This is the native sweep's receipt, after the policy and checkpoint
		// checks under the same decision lock as an interactive answer.
		{Path: "work/mutations.memql", Name: "continueWorkFeedback"}: true,
		// Ownership alone does not establish the pending native checkpoint or
		// its held decision lease; decideApproval validates both before saving.
		{Path: "work/mutations.memql", Name: "saveWorkApprovalGuidance"}: true,
		// Native receipt gates establish owner, exact scope and current version.
		// Callers cannot consume or revoke a receipt by invoking these writers.
		{Path: "work/mutations.memql", Name: "useWorkComputerPermission"}:    true,
		{Path: "work/mutations.memql", Name: "revokeWorkComputerPermission"}: true,
		// Ownership cannot prove a fresh interactive review or hold its decision
		// lease; the native gate verifies the fingerprint and exact parked run.
		{Path: "work/mutations.memql", Name: "refreshWorkComputerPermission"}: true,

		// THE PROVING SUITE'S PUBLISHED RECORD (epic memql#4993, design section
		// G). Caller-scoping is not available even in principle, for the reason
		// the skill edges below give and one of its own: a benchmark is a fact
		// about the DEPLOYMENT rather than about a person. v1:bench:run and
		// v1:bench:sample declare @rowAuthz(clusterOwner) and carry no owner
		// field at all, so there is no actor.userId for a filter to compare
		// against -- and inventing one, by stamping the caller as a run's owner,
		// would turn a cluster-wide measurement into a per-person one and give
		// every signed-in account its own private set of numbers.
		//
		// What barring these from the wire buys is the thing the numbers are
		// FOR. README and docs/public carry published claims marked with the
		// figure each rests on, and TestPublishedClaimsRestOnAScorecardNumber
		// fails the build when the committed scorecard stops agreeing. A
		// client-reachable write here is therefore a primitive for forging the
		// numbers the product is sold on, which is a sharper consequence than
		// the usual "somebody could write a row they should not".
		{Path: "bench/mutations.memql", Name: "createBenchRun"}:    true,
		{Path: "bench/mutations.memql", Name: "createBenchSample"}: true,

		// THE GRANT ROWS (epic memql#5294). Caller-scoping is worse than
		// unavailable here, and that is the whole argument: the obvious owner
		// field is `subjectId`, the person the grant is FOR, and an owned row
		// admits its owner's INSERTS -- so a self-scoped writeGrant would hand
		// every signed-in person a primitive for granting themselves an app,
		// and a self-scoped deactivateGrant would let them revoke a deny that
		// bars them. v1:rbac:grant therefore declares
		// @rowAuthz(clusterOwner, rankFloor="admin") with no owner field at all
		// (the groupMembership shape, D2), and the four relational checks a
		// write needs -- update on principal, holds the capability granted,
		// outranks the subject, is not the subject -- are Go, behind the
		// guarded grantSet / grantRevoke builtins that stamp internal origin.
		{Path: "rbac/mutations.memql", Name: "writeGrant"}:      true,
		{Path: "rbac/mutations.memql", Name: "deactivateGrant"}: true,

		// THE CAPABILITY GRAPH'S EDGES (work spine A1, spec section C). An
		// edge is EVIDENCE that two skills relate, gathered from runs the
		// engine executed and committed only by a run that succeeded -- so a
		// client-reachable write is a claim about executions the caller did
		// not observe, and selection would then read it as structural fact
		// beside its vector matches.
		//
		// Caller-scoping is not available even in principle here, and that is
		// the unusual part worth stating: v1:skills:skillEdge is
		// @rowAuthz(public, requiresIdentity), because the predefined catalog
		// is read by every signed-in person's agents. There is no owner
		// conjunct to narrow by, and adding one would hide the catalog the
		// concept exists to describe. `ownerUserId` on these rows is
		// provenance, never a scope.
		// Shared installed seed content has no actor.userId scope. A caller
		// may propose a private candidate, but cannot impersonate a release.
		{Path: "skills/mutations.memql", Name: "createSkill"}:      true,
		{Path: "skills/mutations.memql", Name: "createSkillEdge"}:  true,
		{Path: "skills/mutations.memql", Name: "proposeSkillEdge"}: true,
		{Path: "skills/mutations.memql", Name: "commitSkillEdge"}:  true,
		{Path: "skills/mutations.memql", Name: "setSkillScripts"}:  true,
		{Path: "skills/mutations.memql", Name: "reinforceSkill"}:   true,

		// design record 2026-09-06-configuration-readiness, section 4.4.
		// recordModuleReadiness writes the engine's OWN OBSERVATION of one
		// node's configuration state -- caller-scoping is not available even
		// in principle, the same shape as the skillEdge entries above:
		// v1:platform:moduleReadiness is @rowAuthz(public, requiresIdentity)
		// and carries no owner field, because every signed-in person reads
		// the same setup-readiness picture. There is no actor.userId to scope
		// the write to, and a client-reachable writer would let any signed-in
		// caller claim any node's module is "configured".
		{Path: "platform/mutations.memql", Name: "recordModuleReadiness"}: true,

		// The probe's figures and the fold's evidence (epic memql#5146).
		//
		// recordModelMeasurement is the one where caller-scoping LOOKS like it
		// would work and does not: the caller IS the machine's owner, so a
		// self-scoped filter admits exactly this call. Scoping answers "whose
		// row is it" and the hazard is not whose -- it is that a legitimate
		// owner could write any figures they like about their own machine and
		// have the fleet route structured work to it on the strength of them.
		// Only the server knows what the probe actually reported.
		//
		// The other two have nobody to scope to at all: v1:platform:modelEvidence
		// declares clusterOwner and carries no owner field, because the question
		// is how a MODEL behaved across the fleet rather than how it behaved for
		// one person. `declined` on the second is also what stops a week's
		// evidence re-proposing, so a client that could write it could silence a
		// demotion nobody declined.
		{Path: "platform/mutations.memql", Name: "recordModelMeasurement"}: true,
		{Path: "platform/mutations.memql", Name: "recordModelEvidence"}:    true,
		{Path: "platform/mutations.memql", Name: "recordEvidenceDecision"}: true,

		// epic memql#5477, pipelines. Two arguments, and neither is "caller
		// scoping was inconvenient".
		//
		// THE TWELVE READS have NO PERSON BEHIND THEIR CALLER. A delivery is
		// GitHub's, the poll and recovery are a schedule's, the driver is an
		// agent replica acting for a run, and the readiness report is the
		// cluster asking about itself -- so actor.userId names nobody, and
		// the reads span every owner by nature: the trigger must find
		// whichever pipelines of a repository exist whoever connected them,
		// the dedup read must find the other path's run for the same head
		// whoever owns it (Review Focus 1: one run, one check run), a push
		// must find the earlier runs of its pull request it supersedes (D11)
		// whoever owns them, recovery must find the run a lost replica
		// stranded, which is the one its owner cannot rescue, and the
		// concluded run whose final check run did not land, which its owner
		// cannot see is stuck; and "is any repository connected" is a fact
		// about the cluster, not about whichever owner asked. A self-scoped
		// filter answers zero rows and no error, which reads exactly like a
		// cluster with nothing connected.
		// Each spells the cluster-owner arm out (`actor.isClusterOwner ==
		// true`) and component/pipelinerun reads under its own synthetic
		// cluster owner; the person-facing reads of the same rows are the
		// owner-scoped `...ForOwner` constructs beside them.
		//
		// THE FOUR WRITES are TESTIMONY. A pipeline row says which
		// installation and grant a cluster drives checks under, and a run row
		// is the conclusion GitHub shows as a required check -- so the thing
		// to refuse is a caller marking their OWN failing run a success or
		// pointing their OWN pipeline at an installation no grant proved.
		// Caller-scoping admits exactly those calls. The only writer is
		// component/pipelinerun, after it has minted a token through the
		// grant and read the manifest, under the owner's borrowed authority.
		{Path: "pipelines/queries.memql", Name: "pipelinesForRepository"}:      true,
		{Path: "pipelines/queries.memql", Name: "pipelinesPolled"}:             true,
		{Path: "pipelines/queries.memql", Name: "pipelinesForScheduledScan"}:   true,
		{Path: "pipelines/queries.memql", Name: "pipelineById"}:                true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsForKey"}:          true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsForPipelineSha"}:  true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsForPipelineTree"}: true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunByCheckRun"}:       true,
		// Scheduled recovery spans owners; the native follow-up restores its source owner.
		{Path: "pipelines/queries.memql", Name: "pipelineRunsAwaitingMaintenance"}:      true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsUnfinished"}:               true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsUnfinishedForPullRequest"}: true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunsFinalCheckRunUnavailable"}: true,
		{Path: "pipelines/queries.memql", Name: "pipelineRunById"}:                      true,
		{Path: "pipelines/queries.memql", Name: "pipelinesActive"}:                      true,
		{Path: "pipelines/mutations.memql", Name: "createPipeline"}:                     true,
		{Path: "pipelines/mutations.memql", Name: "updatePipeline"}:                     true,
		{Path: "pipelines/mutations.memql", Name: "createPipelineRun"}:                  true,
		{Path: "pipelines/mutations.memql", Name: "updatePipelineRun"}:                  true,

		// The push lane (design record 2026-11-05 D4): a claim, a new push and
		// recovery find the push run holding a pipeline's lane whoever owns it.
		{Path: "pipelines/queries.memql", Name: "pipelineRunsUnfinishedForPipelineEvent"}: true,

		// epic memql#5480, pipelines delivery. THE CHANNEL'S TWO WRITES carry a
		// credential's REFERENCE: a channel names the globalSecret the notify
		// stage will resolve and POST to, and is unique by name per owner. Both
		// checks -- the secret's name outside the platform's MEMQL_ namespace,
		// the channel's name unused among the owner's -- are made by the channel
		// builtin in component/pipelinerun before it writes, under the owner's
		// borrowed authority. Caller-scoping would admit exactly the call the
		// checks exist to refuse, the owner naming a secret nobody checked, and
		// a client-reachable write would skip them. THE ONE READ is the notify
		// stage's look at the runs before the one it drives: its reader is the
		// agent replica driving a run, which holds no person's request, and the
		// driver's run reads in this namespace are system reads, so this one is
		// too.
		{Path: "pipelines/queries.memql", Name: "pipelineRunsForPipelineEvent"}: true,
		{Path: "pipelines/mutations.memql", Name: "createPipelineChannel"}:      true,
		{Path: "pipelines/mutations.memql", Name: "updatePipelineChannel"}:      true,

		// A PERSON'S API KEY (design record 2026-11-21-vendor-accounts-and-api-keys).
		// Two rows, v1:router:vendorKey and v1:router:vendorKeyState, written and
		// read by integrations/vendorkeys alone.
		//
		// THE WRITES. Each row claims something only the Go frame that checked can
		// vouch for: that the sealed value is a key the vendor accepted a moment
		// ago, that a label is free, that a person named in a share is somebody
		// the owner may pick, that a verdict is the vendor's answer to a real
		// call. The owned tier's cluster-owner arm would also admit a cluster
		// owner to renaming, defaulting, switching Auto on and lending a key that
		// is not theirs, which is spending somebody else's money; the builtins
		// admit a cluster owner to checking and removing only. And the state row
		// is written as the cluster acting, from whichever replica made the call
		// the key paid for.
		//
		// THE READS. A key's row belongs to its owner, so a read scoped to the
		// caller returns nothing for the two readers that matter most: the
		// resolver finding the keys LENT to a person, and the daily check, which
		// has no person. What a caller may see of a key differs by who they are
		// (owner, borrower, cluster owner) and only the builtins decide it; the
		// one read that carries the sealed value is made inside a request to the
		// vendor. Both concepts are on clientUnreadableConcepts besides.
		{Path: "router/mutations.memql", Name: "createVendorKey"}:        true,
		{Path: "router/mutations.memql", Name: "updateVendorKey"}:        true,
		{Path: "router/mutations.memql", Name: "setVendorKeySharing"}:    true,
		{Path: "router/mutations.memql", Name: "removeVendorKey"}:        true,
		{Path: "router/mutations.memql", Name: "createVendorKeyState"}:   true,
		{Path: "router/mutations.memql", Name: "updateVendorKeyState"}:   true,
		{Path: "router/queries.memql", Name: "vendorKeyById"}:            true,
		{Path: "router/queries.memql", Name: "vendorKeySealedById"}:      true,
		{Path: "router/queries.memql", Name: "vendorKeysForOwner"}:       true,
		{Path: "router/queries.memql", Name: "vendorKeysActiveAtVendor"}: true,
		{Path: "router/queries.memql", Name: "vendorKeyStateById"}:       true,
		{Path: "router/queries.memql", Name: "vendorKeyStatesForKeys"}:   true,
		// What one key paid for this month, for its owner (vendorKeyActivity).
		// The rows are attributed to the people the key is LENT to, so a read
		// scoped to the caller would count only the owner's own calls and report
		// a lent key as unused; the builtin establishes that the caller owns the
		// key, and then reads as the cluster acting. The call concept declares
		// the public tier, so a client-reachable version would also be a way to
		// read who used whose key. It keeps only rows the router itself wrote.
		{Path: "router/queries.memql", Name: "routerCallsPaidByKey"}: true,
	}
	for k := range want {
		if !set[k] {
			t.Errorf("%s in %s no longer carries @serverOnly in the PARSED tree. If that is "+
				"deliberate it needs a caller-scope filter instead -- each of these is "+
				"server-only because caller-scoping is circular or because it is a sweep "+
				"(#2800 / #2883).", k.Name, k.Path)
		}
	}
	for k := range set {
		if !want[k] {
			t.Errorf("%s in %s GAINED @serverOnly. That exempts it from per-row-authz "+
				"classification (the gate short-circuits on hasServerOnly) and drops it from the "+
				"generated SDK, so it needs the same argument the others carry: why is "+
				"caller-scoping impossible here? If the answer is good, add it to `want`.", k.Name, k.Path)
		}
	}
	// These are the live set, keyed by PATH AND NAME. The prose used to say
	// "these six" and went on saying it at nine and at ten -- a hardcoded count
	// in a comment beside a map that grows is a lie with a delay fuse, so it is
	// gone rather than corrected (memql#3063).
	// Collapsing to name-only would defeat the key's stated purpose -- two
	// domains may declare the same construct name, so `activeUsers` in a
	// different file would satisfy the assertion.
	//
	// The assertion is two-way, and the ADDITION direction is the riskier one.
	// A construct DISAPPEARING means it silently lost its origin gate. A
	// construct APPEARING is how an author silences the per-row-authz
	// classification gate, which short-circuits on hasServerOnly -- so a new
	// @serverOnly on a client-facing query must not land with zero test signal.
	// The count is the covered set, not the whole tree. Attributes-bearing kinds
	// only: FunctionDef 476, ConceptDecl 100, ShapeDecl 87, BuiltinDecl 74,
	// SpecDecl 36, PromptDecl 25, ActionDecl 9, CapabilityDecl 8 = 815 of 1091
	// definitions. SeedDecl (185), ToolDecl (43), ProviderDecl (41) and
	// PolicyDecl (7) carry no Attributes field, so there is nothing to read --
	// TestServerOnlyParsedSetCoversEveryAttributedDeclKind is what keeps that
	// honest rather than assumed.
	t.Logf("parsed tree: %d @serverOnly construct(s) across %d attributed declarations", len(set), serverOnlySeen)
}

// TestServerOnlyParsedSetIgnoresSmuggledAnnotations is the failing-first half.
//
// It asserts the property that makes the parsed verdict better than the regex:
// an `@serverOnly` that is not an ANNOTATION -- because it sits inside a
// multi-line string, or inside a block comment -- must not appear in the set.
//
// Both fixtures are the REACHABLE spellings, verified by parsing them rather
// than by hand-reasoning. An earlier version of this test used
// "/*\n@serverOnly\n*/\nquery ..." which does not reach the audit at all: the
// preamble walk breaks on `*/`, so no gate ever saw it. The reachable
// block-comment form opens the comment on an `@`-line so it lands IN the
// preamble.
func TestServerOnlyParsedSetIgnoresSmuggledAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      bool
	}{
		// POSITIVE CONTROL first. Without it every case below passes on a
		// parser that ignores annotations entirely, which is the tautology this
		// test would otherwise be.
		{
			"a real annotation IS honoured",
			"@serverOnly\nconcept probeRealAnnotation {\n  a string\n}\n",
			true,
		},
		{
			"inside a multi-line annotation string",
			"@description(\"note\n@serverOnly\")\nconcept probeSmuggledViaString {\n  a string\n}\n",
			false,
		},
		{
			"inside a block comment opened on an @-line",
			"@description(\"a\") /*\n@serverOnly */\nconcept probeSmuggledViaComment {\n  a string\n}\n",
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parseOneFileForAudit(tc.src)
			if err != nil {
				t.Fatalf("fixture did not parse (%v).\nA fixture that does not parse cannot "+
					"register, so it proves nothing about the audit -- fix the fixture rather "+
					"than deleting the case.", err)
			}

			var got bool
			var decls int
			for _, def := range file.Definitions {
				_, attrs, ok := declNameAndAttributes(def)
				if !ok {
					continue
				}
				decls++
				for _, a := range attrs {
					if a != nil && a.Name == "serverOnly" {
						got = true
					}
				}
			}
			if decls != 1 {
				t.Fatalf("fixture yielded %d named declarations, want 1 -- the case is not "+
					"measuring what it says", decls)
			}
			if got != tc.want {
				t.Errorf("parsed @serverOnly = %v, want %v (%s)", got, tc.want, tc.name)
			}

			// The CONTRAST that justifies the parsed verdict: for the smuggled
			// shapes the old source regex says YES where the parser says no.
			// That gap is the fail-open the issue reported -- the audit exempts
			// the construct while nothing enforces it at runtime.
			byRegex := smuggledServerOnlyRe.MatchString(tc.src)
			if !tc.want && !byRegex {
				t.Errorf("the source regex does NOT match %s either, so this case demonstrates "+
					"no divergence and guards nothing. Either the shape stopped being reachable "+
					"or the fixture is wrong -- check before deleting the case.", tc.name)
			}
		})
	}
}

// smuggledServerOnlyRe is the pattern the audit gates used before this change.
// It exists only so the tests above can show the DIVERGENCE the parsed verdict
// removes; nothing in the audit path consults it.
var smuggledServerOnlyRe = regexp.MustCompile(`(?m)^@serverOnly\b`)

// parseOneFileForAudit parses a fixture through the entry point the TREE LOAD
// uses -- languageCompiler.ParseFileSource, which applies the full rewrite chain
// (StripNonProceduralBlocks + NormaliseAll).
//
// It used to call languageParser.ParseFile, the bare lexer/parser, under a
// comment claiming it was "the same entry point the tree load uses". That was
// false, and the two demonstrably disagree: `@serverOnly` above an
// `automation a {...}` is a parse ERROR to ParseFile and a successful
// FunctionDef with serverOnly=true to ParseFileSource. A fixture validated on
// the bare parser is validated on a path production never runs.
func parseOneFileForAudit(src string) (*languageAst.File, error) {
	return languageCompiler.ParseFileSource(src)
}

// TestServerOnlyParsedSetCoversEveryAttributedDeclKind is the exhaustiveness
// check the type switch cannot give us.
//
// It reflects over every node in the real tree and fails on any type that has an
// `Attributes []*ast.Attribute` field but is not handled by
// declNameAndAttributes. Reflection is the right tool ONLY here: the walk itself
// stays an explicit switch (fast, obvious), and this test is what makes the
// switch's completeness checkable rather than assumed.
func TestServerOnlyParsedSetCoversEveryAttributedDeclKind(t *testing.T) {
	tree, err := dslimports.Load(dsl.Tree())
	if err != nil {
		t.Fatalf("dslimports.Load: %v", err)
	}

	seen := map[string]int{}
	uncovered := map[string]int{}
	for _, file := range tree.Files {
		if file == nil {
			continue
		}
		for _, def := range file.Definitions {
			typeName := fmt.Sprintf("%T", def)
			seen[typeName]++

			_, _, covered := declNameAndAttributes(def)
			if covered {
				continue
			}
			// Not covered -- does it carry Attributes anyway?
			v := reflect.Indirect(reflect.ValueOf(def))
			if v.Kind() != reflect.Struct {
				continue
			}
			f := v.FieldByName("Attributes")
			if f.IsValid() && f.Kind() == reflect.Slice {
				uncovered[typeName]++
			}
		}
	}

	if len(seen) == 0 {
		t.Fatal("walked 0 definitions; this test would pass vacuously")
	}

	names := make([]string, 0, len(uncovered))
	for n := range uncovered {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Errorf("%s carries an Attributes field and appears %d time(s) in the tree, but "+
			"declNameAndAttributes does not handle it -- so every construct of that kind is "+
			"SILENTLY EXCLUDED from the @serverOnly audit. Add a case for it.", n, uncovered[n])
	}

	kinds := make([]string, 0, len(seen))
	for n := range seen {
		kinds = append(kinds, fmt.Sprintf("%s=%d", n, seen[n]))
	}
	sort.Strings(kinds)
	t.Logf("declaration kinds in the tree: %s", strings.Join(kinds, " "))
}
