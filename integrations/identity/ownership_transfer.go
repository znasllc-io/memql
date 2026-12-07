package identity

// OWNERSHIP TRANSFER (memql#4838, settling epic memql#4832's O1).
//
// D3 makes peer rows read-only at every rung, OWNER-TO-OWNER INCLUDED. That is
// the decision, and this is the hole it opens: no human can repair another
// human's rows, so an owner who leaves the company leaves rows no living
// principal can edit, permanently. The previous behaviour -- any cluster owner
// could write any row -- is what made that a non-problem.
//
// WHY TRANSFER AND NOT A WRITE ESCAPE. A break-glass escape is available to
// EVERYONE WHO CAN REACH IT, which is the whole cluster-owner tier, and it
// would hollow out D3 on the day it shipped. Transfer is narrow, names a new
// owner, and leaves the rank rules untouched: the row simply has a different
// owner afterward and every existing predicate keeps its meaning. This is the
// argument component/auth/maintenance_actor.go already makes for its own case,
// quoted there from the campaigns worker -- "a bypass is available to every
// caller that can reach it, whereas an identity is only as powerful as the
// queries it is used for".
//
// THE FOUR THINGS memql#4838 LEFT TO DESIGN, AND WHAT THEY ARE:
//
//  1. WHO MAY INVOKE IT -- a cluster owner. "A rank above both parties" has no
//     answer when both parties are owners, which is the case that motivates
//     the feature; requiring it would make the feature undefined exactly where
//     it is needed. The cluster owner is already the operator of the
//     deployment, and the action is audited.
//
//  2. PER-ROW OR PER-USER -- BOTH, because they are different jobs and the
//     issue says so: offboarding is per-user, a single stuck row is not.
//     `rowId` narrows to one row, `concept` to one concept, neither to
//     everything the departing principal owns but what stampedAtBirth lists,
//     which stays where it was stamped. There is no "transfer
//     everything in the cluster" form: the argument naming the FROM principal
//     is always required, so a transfer always has a subject.
//
//  3. WHAT IT AUDITS -- v1:identity:auditEvent, the DECISIONS log, not
//     authActivity. This changes who may WRITE a set of rows, which is a
//     decision by any reading; authActivity is for routine mechanics two
//     orders of magnitude more numerous.
//
//  4. WHEN IT IS REFUSED -- when it would orphan a concept's own invariants.
//     A row with an EMPTY owner is CLUSTER-OWNED and is skipped rather than
//     transferred: `v1:accounts:account:self` has no meaningful second owner,
//     and handing the deployment's own company to a person is not a transfer,
//     it is a downgrade. A transfer INTO a principal who does not exist is
//     refused outright, because it recreates the exact problem it is here to
//     solve -- and does so silently, since the rows would still be there and
//     still unwritable.
//
// WHAT A TRANSFER LEAVES WHERE IT WAS (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1; Task B8). A transfer of a leaver's rows FINISHES, and its answer and
// its audit entry name every row it found as moved or as left, with the
// reason. A row is never counted as moved because a write was attempted. Four
// reasons leave a row where it was:
//
//   - work_destination: the row is Work kept in an installed deployable. Work
//     is kept apart by destination (MemQL OS, and each installed deployable),
//     a stored Work row is changed only from its own destination, internal
//     origin included, and a transfer is run from MemQL OS (below). The engine
//     is asked BEFORE the write (WorkDestinationWriteRefusal, the function the
//     write's own guard asks) and first, because it is the first refusal the
//     write would meet; nothing is written. Without the question the transfer
//     stopped at the leaver's first row in a deployable, with the concepts
//     sorted before it moved, the rest not, and no audit entry. A leaver's
//     Work in a deployable therefore stays theirs: whether an heir should
//     find it in the deployable, and written by whom, is the owner's decision
//     and is not built.
//   - client_account: the client boundary refuses the person running the
//     transfer a write onto the row, because it is recorded under a client
//     account that has not admitted them, or admitted them as a Viewer, who
//     changes nothing there. The engine is asked BEFORE the write
//     (ClientBoundaryWriteRefusal, the function its write guard calls), and
//     nothing is written. Without the question the write itself is refused,
//     internal origin included, and the transfer stopped there: the rows
//     before it moved, the rest did not, and no audit entry was written.
//   - unplaced_row: the rule for rows with no account refuses them a write
//     onto the row (client approval design, step 3): it records no account,
//     the assignment job has judged it, and until it is placed in one only
//     its owner, the primary owner and the cluster acting for itself change
//     it. An owner-role person who is not the primary owner meets it at every
//     such row of the leaver's. Asked BEFORE the write as well
//     (UnplacedRowWriteRefusal), for the same reason and with the same stop
//     before it was asked.
//   - owner_kept: the write was accepted, and the row, read back, does not
//     name the new owner. The engine puts the stored owner back on every write
//     to an organization's row recorded under an account (organizationRestore,
//     component/memql executor_mutation.go): nothing changes the owner of a
//     site, a package or a campaign, and how ownership of such a row should
//     move is the owner's decision, not built. Before this the transfer counted
//     such a row as moved and its audit entry listed it.
//
// Every other failure still fails the call where it stands, as it always has,
// and the audit entry is still written once, after the loop. Two known stops
// remain, unchanged. An organization's row with NO account refuses the
// transfer's write (organization_required), so a leaver who owns one stops the
// transfer there; rows with no account are outside client approval, and that
// stop is for the owner to decide with how ownership should move. And an
// account the leaver owns refuses it too (account_owner_transfer_required): an
// account's owner moves only through the account ownership transfer, which is
// to be run first. Accounts sort first, so that stop comes before anything has
// moved.
//
// The cluster acting for itself and the operator credential are bound by
// neither the client boundary nor the rule for rows with no account, so
// nothing is left for those two reasons when they run it, and neither is the
// primary owner by the second. Every caller is bound by a row's destination.
//
// A TRANSFER IS RUN FROM MEMQL OS, and a session for a deployable is refused
// before anything is read. It is about everything a person owns; a session for
// a deployable changes Work in that deployable alone, so run there it would
// move the leaver's rows of one deployable and of every kind that is not Work,
// leave the rest, and record that the person had been handed over.
//
// Regression tests: ownership_transfer_boundary_db_test.go,
// ownership_transfer_destination_db_test.go, and
// TestTheEngineCanBeAskedTheTransfersQuestions; component/memql
// TestUnplacedRowWriteRefusalIsWhatTheWriteReturns and
// TestWorkDestinationWriteRefusalIsWhatTheWriteReturns hold those questions to
// the write's own answer.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// transferResult is one row a transfer found. Reason is empty for a row it
// moved, and omitted, so a moved row reads {concept, rowId} exactly as before
// rows could be left. A row left where it was carries one of the reasons
// below.
type transferResult struct {
	Concept string `json:"concept"`
	RowId   string `json:"rowId"`
	Reason  string `json:"reason,omitempty"`
}

// Why a row was left where it was (see the file header).
const (
	// skippedWorkDestination: the row is Work kept in another destination than
	// the session running the transfer, so nothing was written to it.
	skippedWorkDestination = "work_destination"
	// skippedClientAccount: the client boundary refuses the person running the
	// transfer a write onto the row, so nothing was written to it.
	skippedClientAccount = "client_account"
	// skippedUnplacedRow: the rule for rows with no account refuses the person
	// running the transfer a write onto the row, so nothing was written to it.
	skippedUnplacedRow = "unplaced_row"
	// skippedOwnerKept: the row was written and, read back, does not name the
	// new owner.
	skippedOwnerKept = "owner_kept"
)

// The audit entry's sentence for each reason. The boundary refuses a write for
// two reasons, an account that has not admitted the caller and one that made
// them a Viewer (ErrClientAccountViewer), and the first sentence is true of
// both.
const (
	workDestinationSentence = "Work kept in an installed deployable, which is changed only from a session for that deployable"
	clientAccountSentence   = "recorded under a client account the person who ran the transfer is not in, or is only a Viewer of"
	unplacedRowSentence     = "recorded under no account yet, so until it is placed in one only its owner and the primary owner may change it, and the person who ran the transfer is neither"
	ownerKeptSentence       = "written, but read back still naming somebody other than the new owner, which the engine does to every organization's row recorded under an account"
)

// skippedReasons is every reason a transfer leaves a row, with its sentence, in
// the order the audit entry's sentence names them.
var skippedReasons = []struct{ code, sentence string }{
	{skippedWorkDestination, workDestinationSentence},
	{skippedClientAccount, clientAccountSentence},
	{skippedUnplacedRow, unplacedRowSentence},
	{skippedOwnerKept, ownerKeptSentence},
}

// workDestination is the first question the transfer asks the engine about a
// row before it writes it: is this stored row Work kept in another destination
// than the caller's session? component/memql's WorkDestinationWriteRefusal
// answers it through the function the write's own guard asks, so its refusal
// is the one the write would meet.
type workDestination interface {
	WorkDestinationWriteRefusal(ctx context.Context, concept string, stored map[string]any) error
}

// clientBoundary is the next question the transfer asks the engine about a row
// before it writes it: would the client boundary refuse this caller a write
// onto this stored row? component/memql's ClientBoundaryWriteRefusal answers
// it, and it is the function the engine's write guard calls, so its answer is
// the refusal the write would meet. Asked through an interface of its own
// because IntegrationEngineAccess does not carry it.
type clientBoundary interface {
	ClientBoundaryWriteRefusal(ctx context.Context, concept, id string, stored map[string]any) error
}

// unplacedRule is the second question: would the rule for rows with no account
// refuse this caller a write onto the stored row? component/memql's
// UnplacedRowWriteRefusal answers it from the write's own read of the row
// (that rule judges a row by the time its newest version was written, which
// the transfer's read of the versioned table may not see) and through the
// function the write asks, so its refusal is the one the write would meet.
type unplacedRule interface {
	UnplacedRowWriteRefusal(ctx context.Context, concept, id string) error
}

// handleTransferRowOwnership reassigns the declared owner field of every row
// one principal owns to another principal, and reports each row it found as
// moved or as left where it was.
func (i *IdentityIntegration) handleTransferRowOwnership(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	from := strings.TrimSpace(stringArg(args, "fromUserId"))
	to := strings.TrimSpace(stringArg(args, "toUserId"))
	onlyConcept := strings.TrimSpace(stringArg(args, "concept"))
	onlyRow := strings.TrimSpace(stringArg(args, "rowId"))

	if from == "" || to == "" {
		return nil, fmt.Errorf("identity.transferRowOwnership requires fromUserId and toUserId")
	}
	if sameOwnerId(from, to) {
		// Not a no-op worth performing quietly: an operator who typed the
		// same id twice believes they moved something, and an audit row
		// saying a transfer happened would agree with them.
		return nil, fmt.Errorf(
			"identity.transferRowOwnership: fromUserId and toUserId name the same principal (%q). "+
				"Nothing would move, and an audit entry saying otherwise is worse than a refusal", from)
	}

	// WHO MAY INVOKE IT. Read through the access envelope rather than a role
	// string comparison, so this asks the same question IsClusterOwner answers
	// everywhere else.
	access, _ := componentAuth.AccessFromContext(ctx)
	if access == nil || !access.IsClusterOwner() {
		return nil, fmt.Errorf(
			"identity.transferRowOwnership is a cluster-owner action. It rewrites who may write " +
				"another principal's rows, and 'a rank above both parties' has no answer when both " +
				"are owners -- which is the case this exists for")
	}

	// RUN FROM MEMQL OS (the file header). Refused before anything is read.
	if strings.TrimSpace(access.WorkScope) != "" {
		return nil, fmt.Errorf(
			"identity.transferRowOwnership is run from MemQL OS. A session for a deployable changes Work in " +
				"that deployable alone, so a transfer run there would leave most of what the person owns and " +
				"record that they had been handed over")
	}

	if i.engine == nil || i.db == nil {
		return nil, fmt.Errorf("identity.transferRowOwnership needs the engine and a database; this node has neither")
	}

	// THE DESTINATION MUST EXIST. Transferring into a principal who is not
	// there recreates the problem this closes, and does it silently: the rows
	// are still present and still unwritable, with an audit trail saying they
	// were handed over.
	if err := i.assertPrincipalExists(ctx, to); err != nil {
		return nil, err
	}

	moved := make([]transferResult, 0)
	skipped := make([]transferResult, 0)
	// An engine that cannot be asked is asked nothing: every row is written,
	// and a refusal from the write fails the call where it stands, which is
	// what the transfer did before it asked.
	destination, asksDestination := i.engine.(workDestination)
	boundary, asksBoundary := i.engine.(clientBoundary)
	unplaced, asksUnplaced := i.engine.(unplacedRule)
	for _, conceptName := range transferableConcepts(onlyConcept) {
		decl := conceptRowAuthz(conceptName)
		if decl == nil {
			continue
		}
		field := strings.TrimSpace(decl.Owner)
		rows, err := i.rowsOwnedBy(ctx, conceptName, field, from, onlyRow)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			// THE ROW'S WORK DESTINATION, ASKED BEFORE THE WRITE AND FIRST: it is
			// the first refusal the write would meet, and no caller is exempt
			// from it. rowsOwnedBy lists the person's rows in every
			// destination, straight from the table.
			if asksDestination && destination.WorkDestinationWriteRefusal(ctx, conceptName, row.payload) != nil {
				skipped = append(skipped, transferResult{Concept: conceptName, RowId: row.id, Reason: skippedWorkDestination})
				continue
			}
			// THE CLIENT BOUNDARY, ASKED BEFORE THE WRITE. Its refusal is one
			// of the two failures a transfer goes past, and it is asked here,
			// before anything is written, so that a write failing afterwards,
			// for any reason and with any error, the boundary's own included,
			// is never taken for it. Asked on the request's own context: the
			// boundary does not read a call's origin, so this is the answer the
			// write below would meet under its stamp, and the one
			// internal-origin stamp this file holds stays inline in reassignRow
			// (internal_origin_precondition_test.go). The same is true of the
			// rule below.
			if asksBoundary && boundary.ClientBoundaryWriteRefusal(ctx, conceptName, row.id, row.payload) != nil {
				skipped = append(skipped, transferResult{Concept: conceptName, RowId: row.id, Reason: skippedClientAccount})
				continue
			}
			// THE RULE FOR ROWS WITH NO ACCOUNT, asked before the write for
			// the same reason, and after the boundary because the write asks
			// the two in that order. Its refusal is the other failure a
			// transfer goes past: run by an owner-role person who is not the
			// primary owner, the write of a leftover (a row with no account the
			// assignment job has judged) is refused, internal origin included,
			// and the transfer stopped at the first one.
			if asksUnplaced && unplaced.UnplacedRowWriteRefusal(ctx, conceptName, row.id) != nil {
				skipped = append(skipped, transferResult{Concept: conceptName, RowId: row.id, Reason: skippedUnplacedRow})
				continue
			}
			if err := i.reassignRow(ctx, conceptName, row.id, field, to); err != nil {
				return nil, fmt.Errorf("identity.transferRowOwnership: %s %s: %w", conceptName, row.id, err)
			}
			owned, err := i.storedOwnerIs(ctx, conceptName, row.id, field, to)
			if err != nil {
				return nil, fmt.Errorf("identity.transferRowOwnership: %s %s was written but could not be read back: %w", conceptName, row.id, err)
			}
			if !owned {
				skipped = append(skipped, transferResult{Concept: conceptName, RowId: row.id, Reason: skippedOwnerKept})
				continue
			}
			moved = append(moved, transferResult{Concept: conceptName, RowId: row.id})
		}
	}

	if err := i.auditTransfer(ctx, access, from, to, moved, skipped); err != nil {
		// The transfer HAPPENED. Failing the call now would tell the operator
		// it did not, which is a worse lie than a missing audit row -- so this
		// surfaces the audit failure without retracting the fact. The sentence
		// names what was left as well as what moved, because it is then the
		// only record of the transfer there is.
		return nil, fmt.Errorf(
			"identity.transferRowOwnership moved %d row(s) from %q to %q and left %d row(s) where they were, "+
				"but the audit entry could not be written: %w. The transfer STOOD; record it by hand",
			len(moved), from, to, len(skipped), err)
	}

	payload, _ := json.Marshal(map[string]any{
		"fromUserId": from,
		"toUserId":   to,
		"moved":      len(moved),
		"rows":       moved,
		"skipped":    skipped,
	})
	return []memorynodes.MemoryNode{{
		ID:      "transfer:" + from + ":" + to,
		Concept: "integration:identity:ownershipTransfer",
		Payload: payload,
	}}, nil
}

// stampedAtBirth lists the concepts whose owner stays where it was stamped, and why.
//
// A SHORT NAMED LIST, unlike isEvidenceOwnerField, because the reason is about these rows
// and not about their field's name: `ownerUserId` is a real owner everywhere else.
var stampedAtBirth = map[string]string{
	"v1:platform:siteAccessCode": "a code's owner is whoever owned its site when it was minted. It " +
		"follows no later owner of the site, and a transfer that moved it anyway did harm: a whole-user " +
		"transfer moved a code to an heir while its tied site kept its owner. Nothing that decides whether " +
		"a code opens reads the field (the bff's store reads as the cluster acting), and the row tier's " +
		"account arm is what admits the people who manage the deployable",
	"v1:platform:siteAccessSession": "a session is the bff's bookkeeping about a visitor, stamped when it " +
		"opened and read as the cluster acting, and it lasts a day. It is the code's record of being opened, " +
		"so it stays beside the code it was opened with",
	"v1:router:vendorKey": "an API key spends the money of the person who added it, and nobody else may " +
		"come to own it: not a cluster owner by naming the row, and not an heir during an offboarding, who " +
		"would receive a key that is still active and still a default (vendor accounts design, K5 and K16). " +
		"A leaver's keys stay theirs and stop serving because their owner is no longer an active user. The " +
		"engine refuses the move as well, for every writer (owner_held_write_guard.go)",
	"v1:router:vendorKeyState": "the engine's record of what a vendor said about one API key. It carries " +
		"the key's owner so its row tier matches the key's, and it stays beside the key it is about",
	"v1:platform:sourceCredential": "a source credential is one person's sealed access to their " +
		"repositories, and a private source fetches under it as its owner. A transfer that moved it let an " +
		"heir fetch as the person who left (owner decision 2026-11-22). It stays with the person who " +
		"connected it. A package that was handed over stops fetching, with credential_not_found, until its " +
		"new owner selects a connection of their own. The engine refuses the move as well, for every writer",
	"v1:platform:sourceConnection": "a selection one person made from their own source credential. It " +
		"names that credential, so it stays beside it: moved alone it would offer its new owner a connection " +
		"that resolves nothing under them",
	"v1:calendar:accountCalendarEvent": "an event of a shared account calendar names the person who published " +
		"it, and that author is fixed for every writer (component/memql account_calendar.go): the engine puts " +
		"the stored author back on an edit, and refuses the edit to anybody without Calendar in the event's " +
		"account, so a whole-user transfer run from outside that account would stop at the first event. " +
		"Authorship gives nobody access to it, so a leaver's events stay with the account's calendar as they are",
}

// transferableConcepts lists the concepts whose rows carry a transferable
// owner, narrowed to one when the caller named it.
//
// A concept qualifies when it declares the OWNED tier over a named field. The
// self-owned form (`owner="id"`) is excluded: its "owner field" is the row's
// own id, so a transfer would mean renaming the row, which is a different and
// much worse operation than changing who owns it. So is a concept on
// stampedAtBirth, even when it is named: the answer is that nothing moved.
func transferableConcepts(only string) []string {
	names := make([]string, 0)
	for name := range memorynodes.All() {
		if only != "" && name != only {
			continue
		}
		if _, stays := stampedAtBirth[name]; stays {
			continue
		}
		decl := conceptRowAuthz(name)
		if decl == nil || decl.Tier != langparser.RowAuthzOwned {
			continue
		}
		field := strings.TrimSpace(decl.Owner)
		if field == "" || field == langparser.RowAuthzSelfOwnedField {
			continue
		}
		if isEvidenceOwnerField(field) {
			continue
		}
		names = append(names, name)
	}
	// Sorted so a partial failure reports the same progress every time, and
	// so a transfer is replayable in the same order.
	sort.Strings(names)
	return names
}

func sameOwnerId(a, b string) bool {
	return strings.TrimSpace(a) == strings.TrimSpace(b) ||
		bareTail(a) != "" && bareTail(a) == bareTail(b)
}

// bareTail strips a canonical `{concept}:{shortId}` prefix, matching how the
// row gate compares two id spellings.
func bareTail(id string) string {
	id = strings.TrimSpace(id)
	if i := strings.LastIndex(id, ":"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// ownedRow is one row a transfer found: its id as stored, and the decoded
// payload of its newest version, the stored row the client boundary is asked
// about before the transfer writes it.
type ownedRow struct {
	id      string
	payload map[string]any
}

// rowsOwnedBy lists a concept's LATEST rows whose declared owner field names
// the departing principal, each with the payload of that version.
//
// Latest-version only, and that is not an optimisation: MemQL rows are
// append-only, so an id can have a version owned by the subject and a newer
// one owned by somebody else. Transferring on the strength of a superseded
// version would hand away a row that had already moved on.
// staged-data: MUST-NOT-GATE -- a staged row skipped here is left owned by the
// departing principal, which is precisely the permanently-unwritable row this
// whole capability exists to prevent (memql#4838). It would be skipped
// silently, the transfer would report success, and the row would surface as
// unwritable later with an audit trail saying it had been handed over.
// Ownership is orthogonal to publication: who may write a row is not a
// question about whether it is visible yet.
func (i *IdentityIntegration) rowsOwnedBy(ctx context.Context, conceptName, field, owner, onlyRow string) ([]ownedRow, error) {
	var nodes []memorynodes.MemoryNode
	if err := i.db().NewSelect().
		Model(&nodes).
		Where("concept = ?", conceptName).
		OrderExpr(`"createdAt" DESC`).
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("reading %s: %w", conceptName, err)
	}
	seen := map[string]struct{}{}
	out := make([]ownedRow, 0)
	for idx := range nodes {
		id := strings.TrimSpace(nodes[idx].ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if onlyRow != "" && id != onlyRow {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(nodes[idx].Payload, &payload); err != nil {
			continue
		}
		stored := strings.TrimSpace(fmt.Sprint(payload[field]))
		if stored == "" || stored == "<nil>" {
			// CLUSTER-OWNED, and skipped rather than transferred. The `self`
			// account is the case: handing the deployment's own row to a
			// person is not a transfer, it is a downgrade, and there is no
			// second owner for a singleton to have.
			continue
		}
		if !sameOwnerId(stored, owner) {
			continue
		}
		out = append(out, ownedRow{id: id, payload: payload})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].id < out[b].id })
	return out, nil
}

// storedOwnerIs reads one row back after the transfer wrote it and answers
// whether its newest version's owner field names to.
//
// THE COUNT IS WHAT THE STORE HOLDS, never what the write asked for. The engine
// accepts a write to an organization's row recorded under an account and puts
// the stored owner back (organizationRestore), and a before-write automation
// may change any row's payload on its way to the store (component/memql
// before_write.go, which runs before that restore). So every row the transfer
// writes is read back, not only the ones that record an account: which rules
// keep or change an owner is the engine's to decide, and a count that knew
// only one of them would claim a move again when another appeared.
//
// Read through memql_latest_node, the engine's own read of one row's newest
// version: one generic plan for every id, which probes each chunk through an
// index the id leads and then reads the one chunk holding the version it found
// (migration 20261129030000_latest_node_read_by_id, about half a millisecond),
// so a whole-user transfer pays one cheap read per row and no read that plans
// the hypertable. It also answers an observation stored in memory_liveness
// when that is the newest version. Both spellings of the id are read, because
// the engine stores a write under the concept-qualified id whichever spelling
// the row was found under, and the newer answer wins. A row that reads back as
// nothing fails the call: something removed it, and the transfer cannot say
// what it holds.
// staged-data: MUST-NOT-GATE -- this read is the transfer's own evidence of
// what its write did. Gated, a staged row the transfer had just handed over
// would read back as absent, and the transfer would fail, or report as kept in
// its answer and its audit entry a row it moved. Ownership is orthogonal to
// publication, as rowsOwnedBy says.
func (i *IdentityIntegration) storedOwnerIs(ctx context.Context, conceptName, rowId, field, to string) (bool, error) {
	var newest *memorynodes.MemoryNode
	for _, id := range rowIdSpellings(conceptName, rowId) {
		var rows []memorynodes.MemoryNode
		if err := i.db().NewSelect().
			Model(&rows).
			ModelTableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", id).
			Scan(ctx); err != nil {
			return false, err
		}
		for idx := range rows {
			if newest == nil || rows[idx].CreatedAt.After(newest.CreatedAt) {
				newest = &rows[idx]
			}
		}
	}
	if newest == nil {
		return false, fmt.Errorf("no version of the row is stored")
	}
	var payload map[string]any
	if err := json.Unmarshal(newest.Payload, &payload); err != nil {
		return false, fmt.Errorf("decoding %s: %w", newest.ID, err)
	}
	stored, _ := payload[field].(string)
	return sameOwnerId(stored, to), nil
}

// rowIdSpellings is the id a row was found under and, when that is not
// qualified by its concept, the qualified id the engine stores a write to it
// under.
func rowIdSpellings(conceptName, rowId string) []string {
	rowId = strings.TrimSpace(rowId)
	if strings.HasPrefix(rowId, conceptName+":") {
		return []string{rowId}
	}
	return []string{rowId, conceptName + ":" + rowId}
}

// reassignRow writes a new version of one row carrying the new owner.
//
// A raw `insert(` onto an id that already has a row is an UPDATE in this
// engine -- MemQL has no hard delete and no replace; every write is an append
// onto the same id -- and executeWrite read-merges, so naming only the owner
// field leaves every other value exactly as it was. That merge is what makes
// this safe to run over an arbitrary concept whose fields this code has never
// heard of.
//
// INTERNAL ORIGIN is stamped for this one write, inline, as the argument to
// the one Execute that needs it. That is the shape the escape set requires and
// the reason it is scoped: stamping the request's own context would open every
// @serverOnly construct and the write guard for the rest of the request, which
// was built and refuted in memql#2989.
func (i *IdentityIntegration) reassignRow(ctx context.Context, conceptName, rowId, field, to string) error {
	payload, err := json.Marshal(map[string]any{field: to})
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`insert(%s, id=%s, payload=%s)`,
		langparser.QuoteString(conceptName),
		langparser.QuoteString(rowId),
		string(payload))
	_, err = i.engine.Execute(componentAuth.ContextWithInternalOrigin(ctx), query)
	return err
}

// assertPrincipalExists refuses a transfer into a principal the cluster does
// not have.
// staged-data: MUST-NOT-GATE -- gating this reports a staged principal as
// NONEXISTENT and refuses the transfer outright, with a message saying the
// destination user does not exist in a cluster where they plainly do. A false
// denial on the safety check of a recovery path, and the operator's only
// remaining move would be to guess that staging is the cause.
func (i *IdentityIntegration) assertPrincipalExists(ctx context.Context, userId string) error {
	var nodes []memorynodes.MemoryNode
	if err := i.db().NewSelect().
		Model(&nodes).
		Where("concept = ?", conceptIdentityUser).
		OrderExpr(`"createdAt" DESC`).
		Scan(ctx); err != nil {
		return fmt.Errorf("identity.transferRowOwnership: cannot read the principal table to "+
			"confirm %q exists: %w", userId, err)
	}
	for idx := range nodes {
		if !sameOwnerId(nodes[idx].ID, userId) {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(nodes[idx].Payload, &payload); err == nil {
			if active, ok := payload["active"].(bool); ok && !active {
				return fmt.Errorf(
					"identity.transferRowOwnership: %q is deactivated. Transferring into a "+
						"principal who cannot sign in leaves the rows exactly as unwritable as "+
						"they are now, with an audit trail saying they were handed over", userId)
			}
		}
		return nil
	}
	return fmt.Errorf(
		"identity.transferRowOwnership: %q names no principal in this cluster. A transfer into "+
			"a user who does not exist recreates the problem it is here to close, silently -- the "+
			"rows would still be there and still unwritable", userId)
}

// auditTransfer records the decision on v1:identity:auditEvent.
//
// ONE ROW FOR THE WHOLE TRANSFER, not one per row moved. The decision was
// taken once, by one person, about one pair of principals; a row per moved row
// would bury that decision in its own consequences and make an offboarding
// indistinguishable from a flood.
//
// THE ROWS IT LEFT ARE PART OF THE DECISION'S RECORD. The detail lists them
// beside the rows it moved (skipped, with skippedCount, keptCount for the rows
// the engine kept, unplacedCount for the rows the rule for rows with no account
// refused, destinationCount for Work kept in a deployable, and skippedReason,
// the sentence for the reasons that occurred), and
// the outcome stays success: what could be moved was. An auditor reading only
// rowCount would otherwise take a transfer that left half a leaver's rows for a
// complete one. Each reason has a count of its own, the boundary's being what
// the other three leave of skippedCount.
func (i *IdentityIntegration) auditTransfer(ctx context.Context, access *componentAuth.AccessContext, from, to string, moved, skipped []transferResult) error {
	fields := map[string]any{
		"fromUserId":       from,
		"toUserId":         to,
		"rowCount":         len(moved),
		"rows":             moved,
		"skippedCount":     len(skipped),
		"skipped":          skipped,
		"keptCount":        countReason(skipped, skippedOwnerKept),
		"unplacedCount":    countReason(skipped, skippedUnplacedRow),
		"destinationCount": countReason(skipped, skippedWorkDestination),
	}
	if reason := skippedReason(skipped); reason != "" {
		fields["skippedReason"] = reason
	}
	detail, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(
		`mutation createAuditEvent(eventId:%s, occurredAt:%s, category:%s, action:%s, actorUserId:%s, actorEmail:%s, actorRole:%s, targetType:%s, targetId:%s, outcome:%s, detail:%s)`,
		langparser.QuoteString(auditEventId(from, to)),
		langparser.QuoteString(time.Now().UTC().Format(time.RFC3339Nano)),
		langparser.QuoteString("authorization"),
		langparser.QuoteString("row_ownership_transferred"),
		langparser.QuoteString(access.UserId),
		langparser.QuoteString(access.PrimaryEmail),
		langparser.QuoteString(string(access.Role)),
		langparser.QuoteString("rowOwnership"),
		langparser.QuoteString(to),
		langparser.QuoteString("success"),
		string(detail))
	// NO INTERNAL-ORIGIN STAMP HERE, deliberately. v1:identity:auditEvent
	// declares @rowAuthz(clusterOwner), whose create admits a cluster owner or
	// server code (memql#5624), and this caller is a cluster owner by the
	// check above. Stamping anyway would widen a call that does not need
	// widening, which is how an escape becomes ambient.
	_, err = i.engine.Execute(ctx, query)
	return err
}

// skippedReason is the audit entry's sentence for the rows a transfer left
// where they were: the one reason that occurred, in its own sentence, or every
// reason that did, each named by its code, when more than one did. "" when
// nothing was left.
func skippedReason(skipped []transferResult) string {
	var codes, sentences []string
	for _, reason := range skippedReasons {
		if countReason(skipped, reason.code) > 0 {
			codes = append(codes, reason.code)
			sentences = append(sentences, reason.sentence)
		}
	}
	if len(sentences) == 1 {
		return sentences[0]
	}
	named := make([]string, len(codes))
	for idx := range codes {
		named[idx] = codes[idx] + ": " + sentences[idx]
	}
	return strings.Join(named, "; ")
}

// countReason counts the rows left for one reason.
func countReason(skipped []transferResult, reason string) int {
	n := 0
	for _, row := range skipped {
		if row.Reason == reason {
			n++
		}
	}
	return n
}

// conceptIdentityUser names the principal table. Written out rather than
// imported from component/memql, which this package does not depend on.
const conceptIdentityUser = "v1:identity:user"

// conceptRowAuthz reads a concept's declared tier from the registry.
func conceptRowAuthz(name string) *langparser.RowAuthzDecl {
	c, err := memorynodes.Get(strings.TrimSpace(name))
	if err != nil || c == nil {
		return nil
	}
	return c.RowAuthz
}

// stringArg reads a string capability argument, tolerating an absent key.
func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return s
}

// auditEventId derives the audit row's id from the pair and the instant, so a
// second transfer between the same two principals appends rather than
// colliding with the first.
func auditEventId(from, to string) string {
	return fmt.Sprintf("v1:identity:auditEvent:transfer-%s-%s-%d",
		bareTail(from), bareTail(to), time.Now().UTC().UnixNano())
}

// isEvidenceOwnerField reports whether a concept's declared owner field names
// WHO ACTED rather than who owns the row.
//
// v1:identity:authActivity declares `@rowAuthz(owner="actorUserId",
// clusterOwner)`, and the tier is right -- a person reads their own activity.
// But `actorUserId` is a RECORD OF WHO DID SOMETHING, and a transfer that
// rewrote it would re-attribute another principal's session refreshes, blocked
// refreshes, grace-window accepts and PAT authentications to the recipient.
// That log is the evidence refresh-token reuse detection reads (memql#4329);
// silently rewriting it is worse than leaving a row unwritable, which is the
// only thing skipping costs.
//
// KEYED ON THE FIELD NAME, not on a concept list, and the distinction is the
// point: any concept that scopes its rows by WHO ACTED has the same property,
// and a list would have to be remembered by whoever adds the next one. The
// owner-vs-actor distinction is already in the field's name because the
// authors of those concepts drew it there.
//
// It does mean a concept that names its genuine owner field `actorUserId`
// would be skipped. That trade is deliberate: the cost is a row an operator
// has to move by hand, against silently falsifying an audit trail.
func isEvidenceOwnerField(field string) bool {
	return strings.TrimSpace(field) == "actorUserId"
}
