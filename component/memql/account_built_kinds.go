package memql

// WHAT PEOPLE BUILD IN AN ACCOUNT, AND THE RECORDS OF WHAT HAPPENED (client
// approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1).
//
// An account's people share two sorts of owned rows. Some are things a person
// BUILDS and the account goes on using: a site, a package, a pipeline, a
// campaign and its parts (builtKinds). The rest are RECORDS of what happened:
// a delivery, an open, a consent decision, a signup, a deployment, a run
// (recordKinds). The difference matters to one reader. The client boundary's
// one-time pass (client_boundary_pass.go) places in a client account every
// primary person who owns something built there and has no membership row in
// it, so that the people working in an account when client approval begins are
// still in it afterwards. It asks about built rows only: an account holds
// thousands of records, and who made a record says nothing about who works in
// the account today. A kind on neither list is not asked about either (a
// pack's kinds, a kind added later), and TestEveryOrganizationKindIsClassified
// makes whoever adds one to the core decide.
//
// NOTHING HERE CHANGES THE OWNER OF THESE ROWS. Not this file, not the pass,
// not a removal from the account. On a row of an organization-owned kind (the
// site, the package and the campaign kinds, and a shared account calendar's
// events: organizationOwnedConcept) recorded under an account, the engine
// itself puts the stored owner back on every write, whoever writes
// (organizationRestore, executor_mutation.go). A pipeline
// and a release channel are built kinds that rule does not cover, and nothing
// in this work writes their owner either. The cluster relies on an owner
// staying who it was:
//
//   - a deployable's paid call keys, its bookings and its calls are kept under
//     the site's owner and open nothing after the owner changes
//     (integrations/calls/store.go, dsl/calls/queries.memql,
//     docs/public/operate/calls.md);
//   - a package fetches its source under its owner's own source credential
//     (component/packages/credentials.go), and that credential never changes
//     hands (owner_held_write_guard.go);
//   - a pipeline's fleet steps run on its owner's machines
//     (docs/public/operate/pipelines-substrate.md);
//   - only an email rule's owner may arm it (component/emailrules/activate.go);
//   - a package's email sync takes any new version of a template or a brand
//     kit for a person's edit, and stops updating it in place
//     (component/campaigns/package_seed.go).
//
// So a person an account removes keeps what they built there, and it keeps
// running. What that person may still READ is the boundary's to decide, in the
// second half of this work; it is not decided by giving their rows to somebody
// else. How ownership should move, kind by kind, is the owner's decision and
// is not built. TestNobodyChangesTheOwnerOfAnOrganizationRow fails if a way
// past the restore appears, and
// TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner shows what the
// existing whole-user transfer does against it.
//
// WHAT IS NOT AN ORGANIZATION KIND. A kind whose account field is a list
// (account="accountIds": Library artifacts, goals, compose rows) is a person's
// own row shared WITH accounts. A credential and the engine's records about
// one are one person's (ownerHeld). An access code and its session are a
// deployable's bookkeeping about its visitors (visitorAccessKinds). The
// authority records (account, group, membership, invitation, user) are the
// account's structure (authorityRecordKinds).
//
// Regression tests: account_built_kinds_db_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// visitorAccessKinds lists a deployable's access code and the session one
// opens. Both are owned and recorded under an account, so the predicate below
// would take them for organization kinds, and they are neither built by an
// account's people nor a record of their work: the server writes them, each
// stamped with whoever owned the site when the code was minted
// (integrations/identity/ownership_transfer.go's stampedAtBirth says why that
// owner never follows the site's). That package imports this one, so the two
// are named here rather than read from its map.
var visitorAccessKinds = map[string]bool{
	"v1:platform:siteAccessCode":    true,
	"v1:platform:siteAccessSession": true,
}

// authorityRecordKinds lists the authority records: they are the account's
// structure, changed only through account access management.
var authorityRecordKinds = map[string]bool{
	conceptAccount:                 true,
	conceptIdentityGroup:           true,
	conceptIdentityGroupMembership: true,
	"v1:identity:invitation":       true,
	conceptIdentityUser:            true,
}

// builtKinds is the closed list of organization kinds people build: the things
// an account goes on using after they are made, and that the server later acts
// on in their owner's name.
var builtKinds = map[string]string{
	conceptPlatformSite:              "a deployable; shopper forms and access codes borrow its owner's authority",
	conceptPlatformPackage:           "the source a deployable is built from; its pipeline fetches and deploys as its owner",
	"v1:pipelines:pipeline":          "a pipeline definition the account runs; its runs start under its owner",
	"v1:pipelines:channel":           "a release channel the account publishes through",
	"v1:campaigns:campaign":          "a campaign; its sends run as its owner",
	"v1:campaigns:campaignSeries":    "a series of campaigns the account plans",
	"v1:campaigns:journey":           "an automated journey; its steps send as its owner",
	"v1:campaigns:emailRule":         "a sending rule a person set up; only its owner may arm it",
	"v1:campaigns:newsletterBinding": "a newsletter's binding to a site; signups arrive through it",
	"v1:campaigns:senderIdentity":    "an address the account sends from",
	"v1:campaigns:audience":          "an audience definition the account sends to",
	"v1:campaigns:template":          "an email template the account designed",
	"v1:campaigns:emailLayout":       "an email layout the account designed",
	"v1:campaigns:brandKit":          "the account's brand kit",
	"v1:campaigns:testSettings":      "the account's test-send settings",
}

// recordKinds is the organization kinds that are records of what happened.
// They name who made them, and nobody is placed in an account for owning one.
var recordKinds = map[string]string{
	"v1:campaigns:delivery":          "a record of one send",
	"v1:campaigns:engagementEvent":   "a record of an open or a click",
	"v1:campaigns:consentEvent":      "a record of a consent decision",
	"v1:campaigns:journeyEnrollment": "a record of a contact entering a journey",
	"v1:campaigns:newsletterSignup":  "a record of a signup",
	"v1:campaigns:recipient":         "a contact record, reached through its audience",
	"v1:platform:packageDeployment":  "a record of one deployment on a package's timeline",
	"v1:pipelines:run":               "a record of one pipeline run",
	accountCalendarConcept:           "a record of an event a person published to the account's shared calendar; nothing runs from it",
}

// organizationKind reports whether concept is a kind whose rows an account's
// people share and whose owner is a named field: the owned tier, an owner
// field other than "id", and either account="accountId" or
// organizationOwnedConcept. Never an owner-held kind, an access code or its
// session, or an authority record (account, group, membership, invitation,
// user).
func organizationKind(concept string) bool {
	concept = strings.TrimSpace(concept)
	if _, held := ownerHeld[concept]; held || visitorAccessKinds[concept] || authorityRecordKinds[concept] {
		return false
	}
	decl := rowAuthzDeclFor(concept)
	if decl == nil || decl.Tier != langparser.RowAuthzOwned {
		return false
	}
	owner := strings.TrimSpace(decl.Owner)
	if owner == "" || owner == langparser.RowAuthzSelfOwnedField {
		return false
	}
	// account="accountIds" (a list) is deliberately not matched: such a row
	// is its owner's, shared with accounts, and never the account's to keep.
	return strings.TrimSpace(decl.Account) == "accountId" || organizationOwnedConcept(concept)
}

// builtKind reports whether concept is something people build in an account:
// an organization kind on builtKinds.
func builtKind(concept string) bool {
	_, listed := builtKinds[strings.TrimSpace(concept)]
	return listed && organizationKind(concept)
}

// accountBuiltKinds is every built kind, sorted so the reader below walks them
// in the same order every time.
func accountBuiltKinds() []string {
	names := []string{}
	for name := range builtKinds {
		if builtKind(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// accountBuiltRow is one newest row of a built kind recorded under an account:
// its kind, its id and the bare owner it names.
type accountBuiltRow struct{ concept, id, owner string }

// accountBuiltRows is every newest row of a built kind (accountBuiltKinds)
// recorded under the account, with the bare owner it names in either spelling;
// a row naming no owner is left out. It is the ONE reader of these rows, and
// the client boundary pass (client_boundary_pass.go) is its one caller: it
// asks who owns any. It reads; nothing here writes a row.
//
// COST. Rows are decided by the account index readers (AccountKindRowIDs,
// AccountRowHeads), kind by kind, over the built kinds only. It must never
// walk a record kind: those hold thousands of rows per account and nobody is
// placed for owning one.
//
// It takes the *sql.Tx, not bun's: the account readers write $n placeholders,
// which bun's own QueryContext would try to format as its own. The caller's
// transaction is what holds withIndexPlans' transaction-local settings and
// makes every kind read from one instant.
func accountBuiltRows(ctx context.Context, tx *sql.Tx, accountID string) ([]accountBuiltRow, error) {
	var out []accountBuiltRow
	for _, concept := range accountBuiltKinds() {
		field := strings.TrimSpace(rowAuthzDeclFor(concept).Owner)
		ids, err := AccountKindRowIDs(ctx, tx, accountID, concept)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", concept, err)
		}
		for start := 0; start < len(ids); start += accountRowHeadsLimit {
			end := min(start+accountRowHeadsLimit, len(ids))
			err := AccountRowHeads(ctx, tx, concept, ids[start:end], func(newest memorynodes.MemoryNode, _ bool, _ time.Time) error {
				var payload map[string]any
				if json.Unmarshal(newest.Payload, &payload) != nil {
					return nil
				}
				if owner := BareShortId(strings.TrimSpace(stringFromAny(payload[field]))); owner != "" {
					out = append(out, accountBuiltRow{concept: concept, id: newest.ID, owner: owner})
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", concept, err)
			}
		}
	}
	return out, nil
}
