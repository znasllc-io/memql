package memql

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql/dslgate"
)

// THE LAND-TIME GATE for row-authz enforcement (memql#3172).
//
// Enforcement ANDs a declared tier's predicate into every read of the
// concept. For the constructs already in the tree that is a no-op ONLY
// while every one of them already carries the term as a top-level
// conjunct -- which is why Phase 1 declared those concepts at all. One
// new query over a declared concept that omits the conjunct turns this
// change from a no-op into a silent result-set change for whoever calls
// it.
//
// So the measurement is re-derived HERE, at build time, and a
// would-narrow or undecidable entry FAILS. The response to a failure is
// to adjudicate the entry -- fix the query, or declare the read's
// broader scope deliberately -- never to widen the gate.
//
// This is the gate that replaces TestRowAuthzIsInert, retired in the
// same commit that landed enforcement. The tree is never left with
// neither.

type gateRow struct {
	construct string
	concept   string
	tier      string
	predicate string
	verdict   ShadowVerdict
	reason    string
	// rankTier records that the concept declares a rank branch whose
	// injected term has no author spelling (epic memql#4832).
	rankTier bool
	// callerScoped records that the filter carries a top-level conjunct
	// that scopes the read to the caller -- the property this gate keeps
	// checking when implication stops being decidable.
	callerScoped bool
}

// measureDeclaredReads runs the analyzer over every query construct in
// the registry whose DECLARED BINDING names a concept carrying a tier.
//
// Resolution is from fn.BoundConcept, the same source enforcement uses
// at runtime. A gate that found its concepts by reading filter text
// would go quiet for exactly the spellings enforcement covers and this
// gate exists to watch (memql#3172 finding 1).
func measureDeclaredReads(registry *FunctionRegistry) (measured []gateRow, undeclared int, queries int) {
	for _, fn := range registry.List() {
		if fn == nil || fn.FunctionKind != "query" {
			continue
		}
		queries++
		bound := strings.TrimSpace(fn.BoundConcept)
		if bound == "" {
			continue
		}
		concept, err := memoryNodes.Get(bound)
		if err != nil || concept == nil {
			continue
		}
		if concept.RowAuthz == nil {
			undeclared++
			continue
		}
		verdict, reason := AnalyzeShadow(fn.Expr, concept.RowAuthz)
		measured = append(measured, gateRow{
			construct:    fn.Name,
			concept:      bound,
			tier:         string(concept.RowAuthz.Tier),
			predicate:    InjectedPredicate(concept.RowAuthz),
			verdict:      verdict,
			reason:       reason,
			rankTier:     concept.RowAuthz.RankVisible,
			callerScoped: filterIsCallerScoped(fn.Expr, concept.RowAuthz),
		})
	}
	sort.Slice(measured, func(i, j int) bool {
		if measured[i].concept != measured[j].concept {
			return measured[i].concept < measured[j].concept
		}
		return measured[i].construct < measured[j].construct
	})
	return measured, undeclared, queries
}

func loadedTreeRegistry(t *testing.T) *FunctionRegistry {
	t.Helper()
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	registry := newFunctionRegistry()
	if _, _, err := LoadUnifiedFunctions(nil, registry, memoryNodes.DefaultRegistry()); err != nil {
		t.Fatalf("LoadUnifiedFunctions: %v", err)
	}
	return registry
}

// tierDecidesTheRead names the constructs whose filter deliberately carries NO
// caller-scope conjunct because the concept's tier is the whole answer.
//
// AN ADJUDICATION, WHICH IS WHAT THIS GATE ASKS FOR ON A FAILURE ("make the
// broader read deliberate"), and it is not a widening: the entries below are
// checked for a positive property no other construct in the tree has, and a
// stale entry is an error.
//
// THE PROPERTY. Both constructs declare `@requiresRank("admin")`, so their
// CALLER SET is admin and above. Their filter used to carry
// `(ownerUserId==actor.userId || actor.isClusterOwner==true ||
// requiresDeveloperOrAbove)`, and for every caller that annotation admits the
// third arm was TRUE -- so the disjunction was a pass-through and the tier
// (`owner="ownerUserId", rankVisible, unowned="admin", clusterOwner`) decided
// the row set by itself. Epic memql#5166 deleted the spec that third arm named,
// and keeping the other two arms would have been a REGRESSION rather than a
// conservative choice: `own || clusterOwner` is false for every row an admin
// does not own, so an admin would have stopped seeing the client list they
// manage.
//
// WHAT THE GATE CANNOT SEE, and why the entry is here rather than in the
// analyzer: `@requiresRank` bounds who may CALL, which is not a filter term, so
// no amount of reading the filter recovers the argument above. The gate's
// structural complaint is accurate and its behavioural conclusion -- "this
// construct's result set CHANGES for its callers" -- is false for these two.
//
// A FURTHER ENTRY IS A DESIGN DECISION, not a fix. The right question for a new
// candidate is whether every caller the construct admits is one for whom the
// tier ALREADY decides the whole row set; if the answer needs a paragraph about
// what a particular caller sees, the answer is no.
var tierDecidesTheRead = map[string]string{
	// Routes (design record 2026-10-18-routes). Both are @serverOnly and read
	// ONLY under the maintenance principal -- the router resolving a call made
	// under a person's route on whichever replica runs it, and routeSave's name
	// check -- whom the composite tier's clusterOwner arm admits. The owner is
	// an argument the server supplies from the caller's identity, so the
	// injected term leaves the result set exactly as the filter wrote it.
	"routeForOwner": "Routes: @serverOnly, read under the maintenance principal the composite tier admits; the owner is a server-supplied argument the filter requires.",
	"routesOfOwner": "Routes: @serverOnly, read under the maintenance principal, as routeForOwner.",
	// A person's API key and what the engine observed about it (design record
	// 2026-11-21-vendor-accounts-and-api-keys). Six reads, all @serverOnly, all
	// made by integrations/vendorkeys with internal origin, and none carries the
	// caller-scope conjunct, because the conjunct would be wrong for the two
	// readers the rows exist for. A LENT key's row belongs to its owner: the
	// resolver finding the keys a person may spend reads them as the cluster
	// acting, whom the clusterOwner arm admits, and then judges each key's
	// sharing block for that person; the daily check has no person at all. For
	// a person's own list the read runs as the caller, and the tier is the
	// whole answer: their own rows, or every row for a cluster owner, who may
	// see any key's facts (K5). What a caller is then SHOWN is the builtin's to
	// decide, and no client reaches these rows another way: both concepts are
	// on clientUnreadableConcepts. TestVendorKeyRowsAreUnreadableByAClient
	// (vendor_key_rows_db_test.go) is the test that fails if this is wrong: the
	// owner, a borrower, a cluster owner and a stranger read nothing without
	// internal origin, and with it a stranger is still refused by the tier.
	"vendorKeyById":            "API keys: @serverOnly, read by integrations/vendorkeys as the caller or as the cluster acting; the owned tier with its clusterOwner arm decides every row, and a caller-scope conjunct would hide a lent key from the resolver.",
	"vendorKeySealedById":      "API keys, as vendorKeyById: the one read that carries the sealed value, made as the cluster acting inside a request to the vendor, often for a borrower's call.",
	"vendorKeysForOwner":       "API keys, as vendorKeyById: the owner is a server-supplied argument, because the resolver reads a person's keys on whichever replica runs their call and a cluster owner may list anybody's.",
	"vendorKeysActiveAtVendor": "API keys, as vendorKeyById: every active key at a vendor, read as the cluster acting by the resolver of lent keys and by the daily check.",
	"vendorKeyStateById":       "API keys, as vendorKeyById, over the state row read beside its key.",
	"vendorKeyStatesForKeys":   "API keys, as vendorKeyById, over the state rows of a named set of keys.",
	// Shopify propagation hydrates an outbox row reference under the named
	// connector actor. The concepts' @mirroredTo("shopify") declaration is
	// its authority (memql#4378), not cluster ownership. The connector row
	// gate admits that actor and removes only the INJECTED tier predicate;
	// an authored actor.isClusterOwner conjunct would still deny it. These
	// four server-only reads deliberately let the existing admission rules
	// decide: Shopify reads its source, another connector reads nothing, and
	// ordinary internal callers remain subject to the clusterOwner tier.
	// TestPropagationReadDeclarationsKeepTheirAdmissionContract pins each
	// binding and declaration; TestPropagationReadsAdmitOnlyTheirDeclaredAuthority
	// proves the positive and negative answers against a real database.
	"productContentForPropagation":      "memql#5757. Server-only row-reference hydration under the concept's declared Shopify connector; connector admission and the ordinary clusterOwner tier decide every row. An authored owner conjunct would deny the connector the concept admits.",
	"customerNoteForPropagation":        "memql#5757, as productContentForPropagation, over the Shopify-mirrored customer note.",
	"companyLocationNoteForPropagation": "memql#5757, as productContentForPropagation, over the Shopify-mirrored company location note.",
	"creditLimitForPropagation":         "memql#5757, as productContentForPropagation, over the Shopify-mirrored credit limit.",
	// The shared account calendar's two reads (account_calendar.go). An event
	// is shared with every Calendar user of the account it was published to,
	// and the calendar's own read rule, ANDed onto every bound read of the
	// kind beside the tier and the organization boundary, decides it for every
	// person: an event is read only in an account whose calendar the reader
	// may open, whoever published it. An owner conjunct would hide each event
	// from every Calendar user of its account but its author. The test that
	// fails if this is wrong is
	// TestTheSharedCalendarIsReadAndWrittenByTheAccountsCalendarUsers
	// (account_calendar_db_test.go).
	"accountCalendarEventById":      "Shared account calendar: its own read rule and the organization boundary decide every row for every person; an owner conjunct would hide an event from the account's other Calendar users.",
	"accountCalendarEventsInWindow": "Shared account calendar, as accountCalendarEventById, over one window of the selected account's calendar.",

	"clientAccountsBrowse": "memql#5598: the mandatory organization boundary admits accounts to their authorized members, including peer-authored records, and rejects foreign organizations. TestAccountsAndGroupsBrowsePreserveOrganizationMembershipDB proves both sides before pagination.",
	"groupsBrowse":         "memql#5598: the mandatory organization boundary admits an organization's groups to its members, including peer-authored records, and rejects foreign organizations. TestAccountsAndGroupsBrowsePreserveOrganizationMembershipDB proves both sides before pagination.",
	"clientAccountsAll":    "memql#5598: the mandatory organization boundary admits current account members and global cluster operators; creator ownership and an admin floor would exclude authorized organization members. TestOrganizationPiiBoundariesRemainEnforced and TestAccountsAndGroupsBrowsePreserveOrganizationMembershipDB pin the declaration and contact-field access.",
	"clientAccountById":    "memql#5598, as clientAccountsAll -- the same account binding and actor context, narrowed to one account id.",

	// The five group reads (epic memql#5165), and the argument is STRONGER
	// here than for the two above rather than merely analogous.
	//
	// v1:identity:group and v1:identity:groupMembership carry an ownerUserId
	// that is ALWAYS EMPTY -- they are the deployment's rows, not a
	// principal's (D2). So the tier's owner arm matches nobody at all, and
	// `unowned="admin"` is the entire branch: it admits exactly admin and
	// above, which is exactly the caller set `@requiresRank("admin")` already
	// bounds. The tier does not merely decide the row set for these callers,
	// it decides it identically for all of them.
	//
	// WHAT A CONJUNCT WOULD COST. `own || clusterOwner` is false for every
	// admin these reads exist to serve, because nobody owns the rows -- so
	// adding one is a REGRESSION, not a tightening, and it would empty the
	// Users app's Groups section for every caller but a cluster owner. The
	// slug specs that could have spelled a third arm are deleted by
	// memql#5166, for reasons that apply here too.
	//
	// THIS IS THE THIRD ENTRY the note above calls a design decision, and the
	// test it asks for is the one that would fail if the reasoning were wrong:
	// TestGroupQueriesAnswerForSystemActorAndOrganizationMembers drives all
	// five against a real database and asserts BOTH halves -- rows for the
	// caller set the annotation admits, and none for a writer.
	"groupsAll":              "epic memql#5165. ownerUserId is always empty on this concept, so the tier's owner arm matches nobody and unowned=\"admin\" admits exactly the caller set @requiresRank(\"admin\") already bounds. A conjunct would be false for every admin the read serves.",
	"groupById":              "epic memql#5165, as groupsAll -- the same tier, the same annotation, the same always-empty owner.",
	"groupsForAccount":       "epic memql#5165, as groupsAll.",
	"membersOfGroup":         "epic memql#5165, as groupsAll, over v1:identity:groupMembership -- whose ownerUserId is empty for the sharper reason that the natural owner field would be `userId`, and an owned row admits its owner's inserts.",
	"groupsForUser":          "epic memql#5165, as membersOfGroup.",
	"workViewerMemberships":  "memql#5832. Self-filtered by userId, still admitted by the groupMembership account/rank tier. Its ownerUserId is always empty; an owner conjunct would deny members their own active affiliation. TestWorkViewerOrganizationScope exercises membership removal and a different caller.",
	"workViewerOrganization": "memql#5832. Reads one active organization admitted by its existing account/rank tier. The viewer builtin supplies only ids from the caller's active memberships; an owner conjunct would hide member-visible organizations. TestWorkViewerOrganizationScope verifies the boundary.",

	// The four benchmark reads (memql#5216), and the property holds in its
	// STRONGEST form here -- the tier decides the row set IDENTICALLY for
	// every caller the annotation admits, with no owner arm to reason about
	// at all.
	//
	// v1:bench:run and v1:bench:sample have NO owner field: "a benchmark is a
	// fact about the DEPLOYMENT rather than about a person", in the concept's
	// own words. The tier is `clusterOwner, rankFloor="admin"`, so its two
	// arms are "is a cluster owner" and "ranks admin or above" -- and
	// `@requiresRank("admin")` bounds the caller set to exactly the second.
	// Every admitted caller therefore clears the tier for every row.
	//
	// WHAT A CONJUNCT WOULD COST, which is what makes this a design decision
	// rather than a formality: these four USED to carry
	// `actor.isClusterOwner==true`, and that is the bug memql#5216 is filed
	// for. It is false for every admin the OS's Benchmarks section admits, so
	// the screen served them a full set of figures rendered as UNMEASURED --
	// a refusal wearing the costume of a measurement, on the surface built to
	// make an absence legible. Re-adding the conjunct restores that.
	//
	// The test the note above asks for -- the one that fails if this reasoning
	// is wrong -- is TestBenchReadsAnswerForAdminAndRefuseBelowTheFloor, which
	// asserts BOTH halves against the real tier.
	"benchRuns": "memql#5216. The concept has no owner field, so the tier's arms are " +
		"clusterOwner OR rankFloor=\"admin\" -- and @requiresRank(\"admin\") bounds the callers " +
		"to exactly the second, so the tier decides every row for every admitted caller. The " +
		"actor.isClusterOwner conjunct this used to carry is the defect the issue names: false " +
		"for every admin the Benchmarks section admits.",
	"benchRunById":          "memql#5216, as benchRuns -- the same concept, tier and annotation.",
	"benchSamplesForRun":    "memql#5216, as benchRuns, over v1:bench:sample, which is ownerless for the same reason.",
	"benchSamplesForMetric": "memql#5216, as benchSamplesForRun.",

	// The two grant reads (epic memql#5294), the bench argument exactly:
	// v1:rbac:grant has no owner field, its tier's arms are clusterOwner OR
	// rankFloor="admin", and @requiresRank("admin") bounds the callers to
	// exactly the second -- so the tier decides every row for every admitted
	// caller. The test that fails if this reasoning is wrong is
	// TestGrantReadsAnswerForAdminAndRefuseBelowTheFloor
	// (rbac_grant_enforcement_db_test.go), which asserts BOTH halves against
	// the real tier.
	"grantsForSubject":  "memql#5294, as benchRuns: an ownerless clusterOwner-tier concept read at exactly its rankFloor.",
	"grantsForResource": "memql#5294, as grantsForSubject -- the same concept, tier and annotation.",
	"grantById":         "memql#5297, as grantsForSubject -- the same concept, tier and annotation; what grantRevoke reads before it acts.",

	// The certification ladder's values (epic memql#5408), the bench argument at
	// the BOTTOM of the ladder rather than at admin: v1:authoring:ladderPolicy
	// has no owner field -- the numbers are the deployment's -- its tier's arms
	// are clusterOwner OR rankFloor="reader", and @requiresRank("reader") bounds
	// the callers to exactly the second, so the tier decides every row for
	// every admitted caller. `reader` rather than `viewer` because it is the
	// spelling the compiled ladder answers before the rbac catalog is readable;
	// the concept's doc says why that matters at Init. The test that fails if
	// this reasoning is wrong is TestLadderPolicyIsReadableFromTheReaderRungAndRefusedBelowIt
	// (ladder_policy_seed_db_test.go), which asserts BOTH halves against the
	// real tier.
	"ladderPolicyCurrent": "epic memql#5408, as benchRuns: an ownerless clusterOwner-tier concept read at exactly its rankFloor, here the reader rung every predefined role clears.",
	// feedbackPolicyCurrent (epic memql#5414) is ladderPolicyCurrent's twin in
	// every respect: v1:work:feedbackPolicy is an ownerless singleton declared
	// @rowAuthz(clusterOwner, rankFloor="reader") and the query carries
	// @requiresRank("reader"), so the tier decides every row for every caller
	// the floor admits.
	"feedbackPolicyCurrent": "epic memql#5414, as ladderPolicyCurrent: an ownerless clusterOwner-tier singleton read at exactly its rankFloor, the reader rung every predefined role clears.",

	// The Deployables reads (memql#5303, design
	// docs/superpowers/specs/2026-09-11-app-access-grants-design.md, D4 /
	// D12), and the argument is of a THIRD shape: not a rank floor bounding
	// the callers, not an always-empty owner, but a tier that carries a
	// branch NO FILTER CAN SPELL.
	//
	// v1:platform:site, v1:platform:package and v1:platform:packageDeployment
	// declare `@rowAuthz(owner="ownerUserId", clusterOwner,
	// account="accountId")`. That tier is the WHOLE answer for every caller:
	// their own rows (owner arm), every row for a cluster owner (clusterOwner
	// arm), and the rows tied to an account whose group they are in (account
	// arm -- resolved per request from v1:identity:groupMembership, with
	// developer rank and above standing members of every account group by
	// rule). Each of these reads used to carry
	// `(ownerUserId==actor.userId || actor.isClusterOwner==true)`, which is
	// the tier's first two arms WRITTEN OUT and the third omitted -- because
	// the third has no author spelling, exactly as the rank arm has none. An
	// AND with that conjunct can never be widened by the tier: a member of
	// Acme's group was admitted to Acme's sites by the declaration and
	// filtered back out by the query, so the tie was visible to nobody but
	// the owner, and design D4 ("granting Deployables shows a person the
	// deployables they are admitted to by owner, account or rank") was
	// unreachable through the app that exists to show them.
	//
	// DROPPING THE CONJUNCT IS THE DESIGN DECISION, NOT A FIX. What the gate
	// sees is accurate -- the injected predicate is not implied by the filter
	// -- and what it concludes ("the result set changes for the callers") is
	// exactly the change D4 / D12 asks for. The property this entry claims,
	// that the tier already decides the whole row set for every caller, is
	// what the tier's DEFINITION says: there is no caller for whom a stricter
	// answer than "own, or cluster owner, or account-admitted" is correct.
	//
	// The test that fails if this reasoning is wrong is
	// TestAPackageTiedToTheSelfAccountIsReadableByItsGroupAndByStaff
	// (component/packages), which reads packagesAll, packageDeployments,
	// sitesAll and packageById against a real database for a developer, a
	// group member and a stranger -- and asserts BOTH halves, admission and
	// refusal -- plus TestAccountGrantReachesTheAccountView for the account
	// view.
	//
	// Source credentials remain personal tokens and keep their authored owner
	// predicate. Organization-owned site/package update feeds are adjudicated
	// below alongside the client-facing reads.
	"sitesAll":                          "memql#5303, D4 / D12. The tier's account arm has no author spelling, so the written-out `own || clusterOwner` conjunct was the tier minus one arm and an AND with it filtered out every account-admitted row. The tier decides.",
	"siteById":                          "memql#5303, as sitesAll -- and the by-id read every site builtin gates a write on.",
	"sitesForPackage":                   "memql#5303, as sitesAll.",
	"sitesBoundToStore":                 "Connect Shopify 12.5, as sitesAll. Connect reads it as the deployment, which the clusterOwner arm admits to every row -- a site it missed would have its Storefront token changed under somebody who never asked. TestConnectResolvesAndSavesAgainstARealEngine (integrations/shopify).",
	"sitesArchived":                     "memql#5303, as sitesAll.",
	"sitesForAccount":                   "memql#5303, as sitesAll -- the account VIEW, whose whole purpose is the tie the conjunct filtered out. TestAccountGrantReachesTheAccountView.",
	"packagesAll":                       "memql#5303, D4 / D12, as sitesAll over v1:platform:package.",
	"packagesArchived":                  "memql#5303, as packagesAll.",
	"packageById":                       "memql#5303, as packagesAll -- and the by-id read every packages builtin (packageDeploy among them) resolves its target through under the caller's actor.",
	"packageDeployments":                "memql#5303, D4 / D12, as sitesAll over v1:platform:packageDeployment, whose account is copied from its package at open.",
	"packageDeploymentsPending":         "memql#5598: the mandatory organization and app boundary scopes pending runs, including shared organization work; creator-only filtering would hide resumable runs from authorized peers.",
	"packageDeploymentsAwaitingConfirm": "memql#5303, as packageDeployments.",
	"packageDeploymentById":             "memql#5303, as packageDeployments -- the confirm gate's read.",
	"packageDeploymentsInFlight":        "memql#5303, as packageDeployments -- the abandoned sweep's read, under the maintenance actor the clusterOwner arm admits.",

	"deployableDirectorySites":      "memql#5598: mandatory organization/app authorization admits peer-authored directory data and rejects other organizations; TestPlatformDirectorySourcesOrganizationScopeDB executes this query boundary.",
	"deployableDirectorySitesByIds": "memql#5598: mandatory organization/app authorization admits peer-authored directory data and rejects other organizations; TestPlatformDirectorySourcesOrganizationScopeDB executes this query boundary.",
	"deployableDirectoryPackages":   "memql#5598: mandatory organization/app authorization admits peer-authored directory data and rejects other organizations; TestPlatformDirectorySourcesOrganizationScopeDB executes this query boundary.",
	"deployableDirectoryPending":    "memql#5598: mandatory organization/app authorization admits peer-authored directory data and rejects other organizations; TestPlatformDirectorySourcesOrganizationScopeDB executes this query boundary.",
	"packageNamesByIds":             "memql#5598: mandatory organization/app authorization admits peer-authored directory data and rejects other organizations; TestPlatformDirectorySourcesOrganizationScopeDB executes this query boundary.",

	// The access code reads (deployable access codes, design record
	// 2026-10-29), siteById's case over another concept.
	//
	// v1:platform:siteAccessCode declares the SITE'S tier verbatim --
	// `owner="ownerUserId", clusterOwner, account="accountId"` -- because the
	// spec's rule is that whoever manages a deployable sees all of its codes. So
	// the argument is the one the Deployables block above makes: the tier is the
	// WHOLE answer for every caller (the owner's own rows, every row for a
	// cluster owner, and the rows tied to an account whose group the caller is
	// in, developers and above being standing members of every such group), the
	// account arm has no author spelling, and a written-out `own ||
	// clusterOwner` would be the tier minus that arm. The cost of the
	// conjunct is concrete here: the code's owner is the SITE'S owner, so a
	// developer who manages a client's deployable but did not create it would
	// open the Access codes panel to an EMPTY list -- a refusal wearing the
	// costume of 'no codes yet', on the surface built to make an absence
	// legible (the memql#5216 shape).
	//
	// The test that fails if this reasoning is wrong is
	// TestSiteAccessCodesAreReadableByTheAccountsPeopleAndNotByAStranger
	// (site_access_contract_db_test.go): the owner, a member of the account's
	// group and a developer read the code and a stranger gets zero rows, for the
	// list's rows and for both lookups.
	//
	// ALL THREE ARE @serverOnly, and that is not incidental to the argument above:
	// the tier decides what a caller MAY SEE, but the organization a call was made
	// in is the shared gate's to judge, and the shared gate judges builtins and
	// mutations and never a query. So the list a person calls is the
	// siteAccessCodesForSite builtin, and these are the rows beneath it.
	// TestEveryClientCallableAccessCodeActIsAGatedBuiltin holds the line.
	"siteAccessCodeRowsForSite": "Deployable access codes, as siteById over v1:platform:siteAccessCode: the site's composite tier decides every row, and the account arm is what admits the people who manage the deployable but did not create it. The rows under the siteAccessCodesForSite builtin, read by its handler with internal origin under the CALLER's actor, so the tier still decides; the organization gate judges the builtin, which it could never do to this query. TestSiteAccessCodesAreReadableByTheAccountsPeopleAndNotByAStranger.",
	"siteAccessCodeById":        "Deployable access codes, as siteAccessCodeRowsForSite -- the by-id read the regenerate, re-time and remove acts resolve their target through under the CALLER's actor, so the gate an act runs behind admits the same people the list does.",
	"siteAccessCodeByHash":      "Deployable access codes, as siteAccessCodeRowsForSite. @serverOnly, read by the bff under the owner the edge stamped, which the owner arm admits. The tier, not the filter, decides the row, and its account arm admits a member of the code's account, so a forged owner header naming one still reads it: the bff compares the stamp with the site's own owner before it relies on the tier.",

	// Organization-owned reads deliberately admit authorized peer members.
	// PR #5598; TestOrganizationPersistedAttributionAndCrossReplicaMembership
	// exercises actual SQL, named reads, grants, and a separate receiver.
	"audienceById":                  "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"audienceRosterForSend":         "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"audienceRosterSize":            "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"audienceSubscriberCount":       "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"audiences":                     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"newsletterSignupById":          "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"newsletterConsentById":         "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"newsletterForSite":             "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"newslettersForAudience":        "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"newsletterWelcomesForAudience": "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignSeriesForCampaign":     "memql#5598: the mandatory organization and Campaigns app boundary scopes recurring schedules (memql#5764); creator-only filtering would hide schedules from authorized organization peers. TestRecurringCampaignsAcrossReplicas exercises peer writes and revoked authority.",
	"campaignTestSettings":          "memql#5598: the mandatory organization and Campaigns app boundary scopes shared testing configuration; creator-only filtering would hide the selected audience from authorized organization peers. TestOrganizationPersistedAttributionAndCrossReplicaMembership checks this read before and after membership revocation on another engine.",
	"campaignTestRuns":              "memql#5598: the mandatory organization and Campaigns app boundary scopes shared test results; creator-only filtering would hide another teammate's tests. TestOrganizationPersistedAttributionAndCrossReplicaMembership checks this read before and after membership revocation on another engine.",
	"campaignById":                  "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignConsentCountByKind":    "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignDeliveryCountByStatus": "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignEngagementCountByKind": "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignEngagementRefs":        "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignSkipCountByReason":     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignsBrowse":               "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"audienceNamesMatching":         "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"audiencesBrowse":               "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"templatesBrowse":               "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"journeysBrowse":                "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"emailRulesBrowse":              "memql#5598: mandatory organization/app authorization decides the read; TestEmailBrowsePagesSearchAndOrganizationScopeDB preserves authorized peers and rejects foreign organizations before pagination.",
	"campaigns":                     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"campaignsForAccount":           "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"consentEventsBySubscriber":     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"consentStatus":                 "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"deliveriesForCampaign":         "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"deliveriesForRecipients":       "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"deliveryLedgerForCampaign":     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"emailLayoutById":               "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"emailLayoutsForAccount":        "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"brandKitForAccount":            "memql#5598: the mandatory organization and Email app boundary scopes an organization's one brand kit; creator-only filtering would hide the kit from the authorized peers who edit it and make templates with it. TestBrandKitAcrossReplicasAndOrganizations checks a colleague's read and a stranger's.",
	"emailRuleById":                 "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"emailRules":                    "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"journeyById":                   "memql#6032: the mandatory organization and Email app boundary scopes automations to current members; creator-only filtering would exclude authorized organization peers.",
	"journeys":                      "memql#6032: as journeyById; optional status selection narrows the organization-authorized row set.",
	"journeyEnrollmentCounts":       "memql#6032: the mandatory organization and Email app boundary scopes enrollment counts, including authorized peers reviewing shared automations.",
	"journeyEnrollmentsByStatus":    "memql#6032: as journeyEnrollmentCounts: the mandatory organization and Email app boundary scopes the runs an automation lists, including authorized peers reviewing shared automations.",
	"packagesByRepoUrl":             "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"packagesShippingDslDomain":     "docs/superpowers/specs/2026-10-31-deployer-fleet-design.md: @serverOnly, read as the cluster by the model-call seam. A workflow has no person, and it must see every package listing a domain to refuse one that two packages list.",
	"packagesTrackingRepos":         "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"recipientById":                 "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"recipientInAudienceByDigest":   "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",

	// The other half of the digest lookup, in its own alignment section so the
	// longer name does not reflow every line above it.
	"recipientsWithoutDigestInAudience": "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",

	"recipientsForAudience":         "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"sendableRecipientsForAudience": "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"senderIdentities":              "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"senderIdentitiesForAccount":    "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"senderIdentityById":            "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"siteByHostname":                "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"templateById":                  "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"templateAtRevision":            "memql#6032: the same mandatory organization and Email app boundary as templateById applies to the pinned revision; creator-only filtering would hide a peer's published template.",
	"templateForSource":             "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",
	"templateForPackage":            "memql#5598: the mandatory organization and Email app boundary decides this read, as templateForSource. A deploy and an export find a package's template by its file through it, as the deploy's or the exporter's actor; creator-only filtering would hide a colleague's template, and a deploy that colleague confirms would make a second template for a file the organization already has. TestThePackageReadsAreTheOrganizations.",
	"templatesForAccount":           "memql#5598: the mandatory organization and Email app boundary decides this read, as templates. The email export lists the organization's templates through it; creator-only filtering would export only the exporter's own. TestThePackageReadsAreTheOrganizations.",
	"templates":                     "memql#5598: the mandatory organization and app boundary decides this read; creator-only filtering would exclude authorized organization peers.",

	// The four store reads (Connect Shopify, decision D3, design record
	// docs/superpowers/specs/2026-09-23-connect-shopify-design.md section 7),
	// the bench argument without the surface floor.
	//
	// v1:shopify:store has no per-caller slice: every store is the
	// deployment's. Its tier is `clusterOwner, rankFloor="developer"`, so the
	// arms are "is a cluster owner" and "ranks developer or above", and the
	// tier decides the row set for EVERY caller: all of it at the floor, none
	// of it below. No filter can spell a stricter correct answer.
	//
	// WHY NO @requiresRank TO MATCH, unlike bench. Below the floor these reads
	// must answer ZERO ROWS, not an error: canReadStore
	// (platform_site_binding_guard.go), resolveStore (component/packages) and
	// the auto-deploy feed's rankless writer all read "not readable" off an
	// empty result, and an error would fail every deploy they sit on.
	//
	// WHAT A CONJUNCT WOULD COST. These four used to carry
	// `actor.isClusterOwner == true`, which is the tier minus its floor arm,
	// and an AND with it hides every store from the developers D3 admits.
	//
	// The test that fails if this reasoning is wrong is
	// TestStoreReadsAnswerForDeveloperAndAnswerNothingBelowTheFloor
	// (store_read_floor_db_test.go): developer and owner read, admin and writer
	// get zero rows and no error, and a developer's writes stay refused.
	"storeById":            "Connect Shopify D3. An ownerless clusterOwner-tier concept with rankFloor=\"developer\": the tier decides every row for every caller, and below the floor the answer must be zero rows, not an error, for canReadStore's sake.",
	"storeByDomain":        "Connect Shopify D3, as storeById -- the read resolveStore and the auto-deploy feed resolve a manifest's store through.",
	"stores":               "Connect Shopify D3, as storeById.",
	"developmentStoresFor": "Connect Shopify D3, as storeById.",

	// The developer reads of pipeline runs (design record 2026-11-24), the
	// store reads' argument with a surface floor to match. v1:pipelines:run
	// declares `owner="ownerUserId", clusterOwner, account="accountId",
	// rankFloor="developer"`, and @requiresRank("developer") bounds the
	// callers to cluster roles at or above that floor (an organization-scoped
	// role is refused the call), for whom the floor arm admits every row. An
	// owner conjunct is what hid a failure in a repository the developer did
	// not connect. pipelineRunForOwner keeps it: every act resolves through it.
	// The test that fails if this is wrong is
	// TestDevelopersReadEveryPipelineRunAndWriteNone.
	"pipelineRunsBrowseAll": "design record 2026-11-24. @requiresRank(\"developer\") bounds the callers to exactly the set the run tier's rankFloor=\"developer\" admits every row for, so the tier decides the read. TestDevelopersReadEveryPipelineRunAndWriteNone.",
	"pipelineRunView":       "design record 2026-11-24, as pipelineRunsBrowseAll: one run by id for a developer's run page, never a basis for an act.",
}

func TestRowAuthzEnforcementLandGate(t *testing.T) {
	registry := loadedTreeRegistry(t)
	measured, undeclared, queries := measureDeclaredReads(registry)

	counts := map[ShadowVerdict]int{}
	for _, r := range measured {
		counts[r.verdict]++
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n=== rowAuthz enforcement, re-derived at this tree (memql#3172) ===\n\n")
	fmt.Fprintf(&b, "query constructs in the tree      %d\n", queries)
	fmt.Fprintf(&b, "  measured (concept declares)     %d\n", len(measured))
	fmt.Fprintf(&b, "  not measurable (undeclared)     %d\n\n", undeclared)
	fmt.Fprintf(&b, "verdicts over the measured set:\n")
	for _, v := range []ShadowVerdict{ShadowAlreadyImplied, ShadowWouldNarrow, ShadowUndecidable} {
		fmt.Fprintf(&b, "  %-16s %d\n", v, counts[v])
	}
	t.Log(b.String())

	if len(measured) == 0 {
		t.Fatal("measured nothing -- either the tree failed to load or the declarations are gone, " +
			"and a gate that measures nothing passes forever")
	}

	adjudicated := map[string]bool{}
	for _, r := range measured {
		if r.verdict == ShadowAlreadyImplied {
			continue
		}
		if reason, ok := tierDecidesTheRead[r.construct]; ok {
			if strings.HasPrefix(reason, "memql#5598:") && !HasOrganizationBoundary(r.concept) {
				t.Errorf("%s lost its mandatory organization boundary", r.construct)
			}
			adjudicated[r.construct] = true
			continue
		}
		// A RANK-DECLARING TIER IS NOT DECIDABLE BY INSPECTION, and this is
		// the same shape the composite arm in AnalyzeShadow records one level
		// down (memql#4312): without an arm for it, the tier could be
		// DECLARED and then no construct over it could be AUTHORED.
		//
		// The injected predicate for `rankVisible` is
		// `owner || clusterOwner || <rank membership>`, and the rank arm has
		// NO AUTHOR SPELLING -- it is a symbolic node resolved per request
		// against the principal table, deliberately, because a resolved list
		// of user ids in a cached plan would be one caller's answer served to
		// the next. So "does this filter imply the injected term" is a
		// question with no static answer, and this file's doctrine is to
		// report undecidable rather than a confident wrong one.
		//
		// THE EXEMPTION IS NOT A HOLE, because it is replaced by a stricter
		// positive requirement: the construct must still carry a top-level
		// CALLER-SCOPE conjunct. What the gate stops being able to check is
		// whether injection changes the result set -- which for these tiers
		// it certainly does, that being the entire feature. What it keeps
		// checking is that the read is scoped to the caller at all, which is
		// the property that actually protects rows.
		if r.rankTier && r.verdict == ShadowUndecidable {
			if !r.callerScoped {
				t.Errorf("%s over %s declares a rank tier and its filter carries no top-level "+
					"caller-scope conjunct.\n"+
					"A rank tier's injected term cannot be decided by "+
					"inspection, so this gate checks the property it still can: the read must be "+
					"scoped to the caller. Add the tier's own composite term as a conjunct.",
					r.construct, r.concept)
			}
			continue
		}
		t.Errorf("%s over %s (tier %s) is %s under enforcement: %s\n"+
			"Enforcement ANDs %q into every read of this concept, so this construct's result "+
			"set CHANGES for its callers.\n"+
			"Adjudicate the entry -- add the conjunct if the read should be scoped, or make the "+
			"broader read deliberate (a different tier on the concept, or a construct that does "+
			"not bind it). Do NOT widen this gate: it is the only thing standing between a new "+
			"query and a silent result-set change (memql#3172).",
			r.construct, r.concept, r.tier, r.verdict, r.reason, r.predicate)
	}

	// A STALE ADJUDICATION IS WORSE THAN A MISSING ONE: it reports that a
	// broader read was considered and accepted, for a construct that has since
	// been scoped, renamed or deleted -- so the next reader trusts a line that
	// measures nothing. The same rule callerArgSelectionExemptions follows.
	for construct, reason := range tierDecidesTheRead {
		if !adjudicated[construct] {
			t.Errorf("tierDecidesTheRead names %q (%s), but the gate did not flag it.\n"+
				"Either the construct now carries a caller-scope conjunct -- in which case remove "+
				"the entry -- or it no longer exists under that name.", construct, reason)
		}
	}
}

// REGRESSION (memql#3172 acceptance criterion): a query over a declared
// concept with the ownership conjunct removed narrows under enforcement,
// and the gate above catches it.
//
// Both halves matter. Without the first, enforcement could be a no-op
// and the gate would still be green. Without the second, the gate could
// be blind and enforcement would change result sets with nothing
// watching.
func TestGateCatchesAStrippedOwnershipConjunct(t *testing.T) {
	registry := loadedTreeRegistry(t)
	decl := declFor(t, declaredOwnedConcept)

	// Pick a REAL construct over the declared concept and take the
	// ownership conjunct back out of a copy of its filter. The first
	// candidate whose remainder is renderable back to source wins --
	// re-parsing the remainder is what keeps this test honest, since a
	// hand-assembled AST could carry a shape the parser would never
	// produce.
	var (
		victim   *Function
		stripped ExpressionNode
	)
	candidates := registry.List()
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	for _, fn := range candidates {
		if fn == nil || fn.FunctionKind != "query" || fn.BoundConcept != declaredOwnedConcept {
			continue
		}
		if verdict, _ := AnalyzeShadow(fn.Expr, decl); verdict != ShadowAlreadyImplied {
			continue
		}
		remainder := stripOwnerConjunct(unwrapToFilter(fn.Expr), decl.Owner)
		if remainder == nil || !renderableFilter(remainder) {
			continue
		}
		victim, stripped = fn, remainder
		break
	}
	if victim == nil {
		t.Fatalf("no construct over %s carries a strippable ownership conjunct with a renderable "+
			"remainder", declaredOwnedConcept)
	}

	// HALF ONE: the gate catches it.
	verdict, reason := AnalyzeShadow(stripped, decl)
	if verdict == ShadowAlreadyImplied {
		t.Fatalf("%s still reads as already-implied after its ownership conjunct was removed "+
			"(%s) -- the land-time gate would not catch the very change it exists to catch",
			victim.Name, canonicalExpression(stripped))
	}
	t.Logf("stripped %s: %s (%s)", victim.Name, verdict, reason)

	// HALF TWO: enforcement puts it back, so the read is narrowed again.
	e := probeEngine(t, declaredOwnedConcept, map[string]string{
		"probeStripped": strippedFilterSource(t, stripped),
	})
	plan, err := e.parseWithFunctions("probeStripped()", e.functions, nil, false)
	if err != nil {
		t.Fatalf("parse the stripped construct: %v", err)
	}
	if !plan.RowAuthzInjected {
		t.Fatal("the stripped construct was not enforced")
	}
	if got, _ := AnalyzeShadow(plan.Root, decl); got != ShadowAlreadyImplied {
		t.Fatalf("the stripped construct's PLAN is still %q after enforcement: %s",
			got, canonicalExpression(plan.Root))
	}
}

// stripOwnerConjunct removes every top-level `<owner> == actor.userId`
// conjunct from an expression, which is what a newly-authored query
// that forgot the term looks like.
func stripOwnerConjunct(expr ExpressionNode, ownerField string) ExpressionNode {
	logical, ok := expr.(*LogicalExpression)
	if !ok {
		if isOwnerScopeLeaf(expr, ownerField) {
			return nil
		}
		return expr
	}
	if logical.Op != LogicalAnd {
		return expr
	}
	left := stripOwnerConjunct(logical.Left, ownerField)
	right := stripOwnerConjunct(logical.Right, ownerField)
	switch {
	case left == nil && right == nil:
		return nil
	case left == nil:
		return right
	case right == nil:
		return left
	default:
		return &LogicalExpression{Op: LogicalAnd, Left: left, Right: right}
	}
}

// strippedFilterSource renders a stripped filter back to source so the
// probe engine can re-parse it through the real pipeline rather than
// having a hand-assembled AST smuggled past the parser.
func strippedFilterSource(t *testing.T, expr ExpressionNode) string {
	t.Helper()
	switch node := expr.(type) {
	case *ComparisonExpression:
		return comparisonSource(t, node)
	case *LogicalExpression:
		op := " && "
		if node.Op == LogicalOr {
			op = " || "
		}
		return "(" + strippedFilterSource(t, node.Left) + op + strippedFilterSource(t, node.Right) + ")"
	default:
		t.Fatalf("cannot render %T back to source; pick a simpler victim construct", expr)
		return ""
	}
}

func comparisonSource(t *testing.T, cmp *ComparisonExpression) string {
	t.Helper()
	field := cmp.Field.Raw
	if field == "" {
		field = strings.Join(cmp.Field.Parts, ".")
	}
	switch v := cmp.Value.(type) {
	case string:
		return fmt.Sprintf("%s%s%q", field, cmp.Operator, v)
	case bool:
		return fmt.Sprintf("%s%s%t", field, cmp.Operator, v)
	default:
		t.Fatalf("cannot render comparison value %T back to source", v)
		return ""
	}
}

// renderableFilter reports whether an expression is made only of the
// shapes strippedFilterSource can put back into source: AND/OR chains
// over comparisons against string or bool literals. Anything else (an
// arg reference, a `when(...)` guard, a spec reference) means picking a
// different victim rather than smuggling a hand-built AST past the
// parser.
func renderableFilter(expr ExpressionNode) bool {
	switch node := expr.(type) {
	case *ComparisonExpression:
		switch node.Value.(type) {
		case string, bool:
			return true
		default:
			return false
		}
	case *LogicalExpression:
		return renderableFilter(node.Left) && renderableFilter(node.Right)
	default:
		return false
	}
}

// The gate must be resolvable from the declared binding, not from
// filter text -- otherwise it goes quiet on exactly the spellings
// memql#3172 finding 1 is about.
func TestLandGateResolvesConceptsFromTheDeclaredBinding(t *testing.T) {
	registry := loadedTreeRegistry(t)
	measured, _, _ := measureDeclaredReads(registry)

	byFilterText := 0
	for _, r := range measured {
		fn, err := registry.Get(r.construct)
		if err != nil || fn == nil {
			continue
		}
		if extractConceptFromExpression(fn.Expr) == r.concept {
			byFilterText++
		}
	}
	if len(measured) == 0 {
		t.Fatal("nothing measured")
	}
	t.Logf("%d of %d measured constructs would ALSO have been found by filter text; the "+
		"remainder are found only because the gate reads the declared binding",
		byFilterText, len(measured))

	// The declaration is the source of truth: every measured construct
	// must have a bound concept that declares a tier, whatever its
	// filter says.
	for _, r := range measured {
		fn, err := registry.Get(r.construct)
		if err != nil || fn == nil {
			t.Fatalf("construct %s vanished from the registry", r.construct)
		}
		if strings.TrimSpace(fn.BoundConcept) != r.concept {
			t.Fatalf("%s was measured against %s but declares %s",
				r.construct, r.concept, fn.BoundConcept)
		}
	}
}

// The tier the gate reports is the tier the concept declares -- no
// hypothesising, no inference. Guards against a future edit teaching
// the gate to guess a tier for an undeclared concept, which would make
// its verdicts unactionable.
func TestLandGateReportsOnlyDeclaredTiers(t *testing.T) {
	registry := loadedTreeRegistry(t)
	measured, _, _ := measureDeclaredReads(registry)
	for _, r := range measured {
		c, err := memoryNodes.Get(r.concept)
		if err != nil || c == nil || c.RowAuthz == nil {
			t.Fatalf("%s was measured against %s, which declares nothing", r.construct, r.concept)
		}
		if string(c.RowAuthz.Tier) != r.tier {
			t.Fatalf("%s: measured tier %q, declared tier %q", r.construct, r.tier, c.RowAuthz.Tier)
		}
		if c.RowAuthz.Tier == langparser.RowAuthzPublic && r.predicate != "" {
			t.Fatalf("%s declares public but the gate reports the predicate %q", r.concept, r.predicate)
		}
	}
}

// filterIsCallerScoped reports whether a filter carries a TOP-LEVEL conjunct
// that scopes the read to the caller.
//
// It is deliberately weaker than AnalyzeShadow's implication check and answers
// a different question: not "does injecting change the result set" but "is
// this read scoped to whoever is asking at all". That is the property a rank
// tier still lets this gate verify, and it is the one that protects rows.
//
// A conjunct qualifies when it is an owner-scope leaf, a cluster-owner leaf, a
// recognised actor gate, or a DISJUNCTION whose every arm is one of those --
// which is the shape the composite tier's own predicate takes, and therefore
// the shape every construct over such a concept is already written in.
func filterIsCallerScoped(expr ExpressionNode, decl *langparser.RowAuthzDecl) bool {
	conjuncts, ok := topLevelConjunctsOf(unwrapToFilter(expr))
	if !ok {
		return false
	}
	for _, c := range conjuncts {
		if callerScopeNode(c, decl) {
			return true
		}
	}
	return false
}

func callerScopeNode(node ExpressionNode, decl *langparser.RowAuthzDecl) bool {
	switch n := node.(type) {
	case *LogicalExpression:
		if n.Op != LogicalOr {
			// A conjunction inside a conjunct: either half scoping the read
			// scopes it, the same way a top-level conjunct does.
			return callerScopeNode(n.Left, decl) || callerScopeNode(n.Right, decl)
		}
		// A DISJUNCTION scopes the read only when EVERY arm does -- one
		// unscoped arm returns rows the others would have excluded, which is
		// the fail-open memql#2839 closed.
		return callerScopeNode(n.Left, decl) && callerScopeNode(n.Right, decl)
	case *SpecReferenceExpression:
		// An actor gate, recognised by the SAME regex dslgate uses, so this
		// gate and the composition rule cannot disagree about what counts as
		// one. A gate neither knows is not a gate to either.
		return dslgate.AdminGateRe.MatchString(" " + n.Name + " ")
	default:
		return isOwnerScopeLeaf(node, decl.Owner) || isClusterOwnerLeaf(node)
	}
}
