package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/metrics"
)

// The rule for rows with no account on the READ path (client approval design,
// step 3; Task D2 of the plan for steps 2 to 4): the rule's node AND-ed into
// every bound read of a ruled kind, in SQL and in the row gate, the cache keys
// and what a node keeps cached when the job's progress moves.
// unplaced_rows_db_test.go holds the rule's own functions against a database;
// this file holds what a read returns once they are wired in.
//
// THE CAST (boundaryCast, client_boundary_reads_db_test.go): primary-owner, the
// person the primary account names, and so the primary owner; own2, a second
// owner-role person whom the cluster-owner arm admits to every folder; dev, a
// developer; and the client's own people member and stranger (viewers). Every
// test turns account recording on (it is off for every test by default) and
// writes the job's progress itself: a finished pass an hour ago for the kinds
// it reads, which the engine then reads (recordAccountsAndJudge). A row is
// "old" when its only version was written before that pass, and "fresh" when
// after.

const (
	unplacedFolder     = "v1:library:folder"
	unplacedFile       = "v1:library:file"
	unplacedNote       = "v1:notes:note"
	unplacedAttachment = "v1:common:attachment"
	unplacedRecord     = "v1:data:record"
	unplacedWorkspace  = "v1:workbench:workspace"
)

// recordAccountsAndJudge turns account recording on for e, until the test
// ends, and writes a finished pass of each kind at an hour ago, which e then
// reads. It returns the pass's verified time.
func recordAccountsAndJudge(t *testing.T, e *MemQLEngine, kinds ...string) time.Time {
	t.Helper()
	e.SetAccountStampingEnabled(true)
	t.Cleanup(func() { e.SetAccountStampingEnabled(false) })
	vt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for _, kind := range kinds {
		seedVerifiedThrough(t, e, kind, vt)
	}
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	return vt
}

// leftoverCast is boundaryCast with account recording on and a finished pass
// of the folder, note and attachment kinds. It returns the pass's time.
func leftoverCast(t *testing.T) (*MemQLEngine, time.Time) {
	t.Helper()
	e := boundaryCast(t)
	return e, recordAccountsAndJudge(t, e, unplacedFolder, unplacedNote, unplacedAttachment)
}

// folderAt plants one folder owned by owner whose only version was written at
// `at`. account "" records none; extra is merged last, so a test can state an
// empty, null or blank account.
func folderAt(t *testing.T, e *MemQLEngine, id, owner, account string, at time.Time, extra map[string]any) {
	t.Helper()
	payload := map[string]any{"name": id}
	for key, value := range extra {
		payload[key] = value
	}
	seedRowAt(t, e, unplacedFolder, id, "ownerUserId", userRef(owner), account, at, payload)
}

// searchPage is one page of conceptRowsSearch, the Concepts inspector's read:
// a BOUND read of any kind (a request-local query with a declared binding, so
// the plan carries the tier and the rule's node), newest first, ten rows a
// page, under the caller's ordinary row authorization. Every folder query in
// dsl/library/queries.memql pins the owner to the caller, so this is the bound
// read of somebody else's folder that the cluster-owner arm answers whole.
func searchPage(t *testing.T, e *MemQLEngine, ctx context.Context, concept, needle, cursor string) ([]string, string) {
	t.Helper()
	call := fmt.Sprintf(`builtin conceptRowsSearch(conceptId: %s, search: %s`, langparser.QuoteString(concept), langparser.QuoteString(needle))
	if cursor != "" {
		call += ", cursor: " + langparser.QuoteString(cursor)
	}
	res, err := e.Execute(ctx, call+")")
	require.NoError(t, err, "%s", call)
	rows := MaterializeRows(res)
	require.Len(t, rows, 1, "the search answers one page")
	page := rows[0]
	if payload, ok := page["payload"].(map[string]any); ok {
		page = payload
	}
	ids := []string{}
	list, _ := page["rows"].([]any)
	for _, item := range list {
		row, _ := item.(map[string]any)
		if id, _ := row["id"].(string); id != "" {
			ids = append(ids, BareShortId(id))
		}
	}
	next, _ := page["nextCursor"].(string)
	return ids, next
}

// searchFinds reports whether the first page of a search for needle holds id.
func searchFinds(t *testing.T, e *MemQLEngine, ctx context.Context, concept, needle, id string) bool {
	t.Helper()
	ids, _ := searchPage(t, e, ctx, concept, needle, "")
	for _, found := range ids {
		if found == id {
			return true
		}
	}
	return false
}

// readsByEveryPath is what each of the three reads of a row answers the caller:
// the bound search, the raw read of the whole kind and the row gate over the
// row as stored.
type readsByEveryPath struct{ bound, raw, gate bool }

func readEveryWay(t *testing.T, e *MemQLEngine, ctx func() context.Context, concept, needle, id string) readsByEveryPath {
	t.Helper()
	return readsByEveryPath{
		bound: searchFinds(t, e, ctx(), concept, needle, id),
		raw:   rootsVisibleTo(t, e, ctx(), rawRead(concept))[id],
		gate:  gateAdmitsStored(t, e, ctx(), concept, id),
	}
}

var (
	readByAll  = readsByEveryPath{true, true, true}
	readByNone = readsByEveryPath{false, false, false}
	member     = func(t *testing.T, e *MemQLEngine) func() context.Context {
		return session(t, e, "member", clientOwnerRole)
	}
	stranger = func(t *testing.T, e *MemQLEngine) func() context.Context {
		return session(t, e, "stranger", clientOwnerRole)
	}
	primaryOwner = func(t *testing.T, e *MemQLEngine) func() context.Context {
		return session(t, e, "primary-owner", auth.RoleOwner)
	}
	ownerTwo = func(t *testing.T, e *MemQLEngine) func() context.Context {
		return session(t, e, "own2", auth.RoleOwner)
	}
	developer = func(t *testing.T, e *MemQLEngine) func() context.Context {
		return session(t, e, "dev", auth.RoleDeveloper)
	}
)

// session is a fresh own-session request of user on e each time it is called.
func session(t *testing.T, e *MemQLEngine, user string, role auth.Role) func() context.Context {
	return func() context.Context { return ownSession(t, e, user, role) }
}

// theCluster is the cluster acting for itself, in the two forms the tests use:
// the fixtures' seeder and a named system actor.
func theCluster() map[string]func() context.Context {
	return map[string]func() context.Context{
		"the seeder":       groupSeedCtx,
		"the system actor": func() context.Context { return auth.ContextWithSystemActor(context.Background(), "unplaced-reads") },
	}
}

// unplacedRowAdmits asks the rule's row half alone about one row as stored, on
// a request of its own. For a reader whose tier would refuse the row whatever
// the rule says (a borrow carries no cluster-owner role), this is the rule's
// answer.
func unplacedRowAdmits(t *testing.T, e *MemQLEngine, ctx context.Context, concept, id string) bool {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s was not stored", concept, id)
	return unplacedRowAllowed(contextWithAccountScopeMemo(ctx, e), row)
}

// TestALeftoverRowIsReadOnlyByItsOwnerThePrimaryOwnerAndTheCluster is Review
// Focus 3 (D5, D16): a row of a ruled kind that the job has judged and left
// with no account is read by the person it names as its owner, the primary
// owner and the cluster acting for itself, and by nobody else, however their
// tier would admit them.
func TestALeftoverRowIsReadOnlyByItsOwnerThePrimaryOwnerAndTheCluster(t *testing.T) {
	e, vt := leftoverCast(t)
	folderAt(t, e, "folder-leftover", "member", "", vt.Add(-time.Hour), map[string]any{"name": "Leftover"})
	// The control beside it: the same kind, owner and account, written after
	// the job's last look. Whatever refuses the leftover below and admits
	// this is the rule, not the reader's tier.
	folderAt(t, e, "folder-fresh", "member", "", vt.Add(time.Minute), map[string]any{"name": "Leftover too"})

	// Its owner, through the Library's own read and the gate, in their own
	// session and in work borrowed in their name.
	require.True(t, rootsVisibleTo(t, e, member(t, e)(), `query libraryFolders()`)["folder-leftover"], "the owner lists their own leftover")
	require.True(t, gateAdmitsStored(t, e, member(t, e)(), unplacedFolder, "folder-leftover"), "the gate admits the owner")
	require.True(t, unplacedRowAdmits(t, e, auth.ContextWithUserActor(context.Background(), "member"), unplacedFolder, "folder-leftover"),
		"work borrowed in the owner's name is the owner's")

	// The primary owner, by every read, and work borrowed in his name.
	require.Equal(t, readByAll, readEveryWay(t, e, primaryOwner(t, e), unplacedFolder, "Leftover", "folder-leftover"), "the primary owner")
	require.True(t, unplacedRowAdmits(t, e, auth.ContextWithUserActor(context.Background(), "primary-owner"), unplacedFolder, "folder-leftover"),
		"work borrowed in the primary owner's name is his")

	// The cluster acting for itself.
	for name, ctx := range theCluster() {
		require.True(t, rootsVisibleTo(t, e, ctx(), rawRead(unplacedFolder))["folder-leftover"], "%s reads the leftover", name)
		require.True(t, gateAdmitsStored(t, e, ctx(), unplacedFolder, "folder-leftover"), "the gate admits %s", name)
	}

	// Everybody else. own2 holds the owner role, so the cluster-owner arm
	// admits them to every folder: the refusal is the rule's, as the fresh
	// control shows. A developer is refused a folder by its tier as well; the
	// undeclared kind below is where a developer's refusal is the rule's
	// alone (TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly).
	require.Equal(t, readByNone, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Leftover", "folder-leftover"), "own2 reads the leftover")
	require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Leftover", "folder-fresh"), "control: own2 reads the fresh folder")
	require.False(t, unplacedRowAdmits(t, e, auth.ContextWithUserActor(context.Background(), "own2"), unplacedFolder, "folder-leftover"),
		"work borrowed in another person's name is that person's, and the rule binds them")
	require.Equal(t, readByNone, readEveryWay(t, e, developer(t, e), unplacedFolder, "Leftover", "folder-leftover"), "a developer reads the leftover")

	// AdmitSourceRow, the gate integrations ask of rows they read directly
	// (and a top-level builtin's rows, through the same wrapper).
	row, found, err := authorityRow(context.Background(), e.database(), unplacedFolder, "folder-leftover")
	require.NoError(t, err)
	require.True(t, found)
	source := func(ctx context.Context) bool {
		return AdmitSourceRow(contextWithAccountScopeMemo(contextWithRankScopeMemo(ctx, e), e), row)
	}
	require.True(t, source(member(t, e)()), "AdmitSourceRow admits the owner")
	require.True(t, source(primaryOwner(t, e)()), "AdmitSourceRow admits the primary owner")
	require.False(t, source(ownerTwo(t, e)()), "AdmitSourceRow refuses own2 the leftover")
}

// TestARowTheJobHasNotJudgedReadsAsBefore is Review Focus 3's other half: a row
// with no account written after the job's last look may still be assigned (the
// cluster's own write, a parent with no account yet), and reads as it does on
// main until the job's next pass judges it. So does a row its writer stamped a
// moment before the pass began and committed after the pass read past it: the
// job reads such a row again on its next pass (assignmentLateCommitSlack), so
// it has not been judged yet either (D1's concern 8).
func TestARowTheJobHasNotJudgedReadsAsBefore(t *testing.T) {
	e, vt := leftoverCast(t)
	folderAt(t, e, "folder-fresh", "member", "", vt.Add(time.Minute), map[string]any{"name": "Fresh"})
	folderAt(t, e, "folder-late", "member", "", vt.Add(-assignmentLateCommitSlack/2), map[string]any{"name": "Fresh too"})
	folderAt(t, e, "folder-judged", "member", "", vt.Add(-2*assignmentLateCommitSlack), map[string]any{"name": "Fresh not"})

	require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Fresh", "folder-fresh"), "a row written after the job's last look")
	require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Fresh", "folder-late"),
		"a row stamped within the slack the job reads again on its next pass")
	require.Equal(t, readByNone, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Fresh", "folder-judged"),
		"control: a row stamped before that slack is judged")
}

// TestTheRuleWaitsForTheKindsFirstPass: the rule follows the one-way state that
// exists. A kind the job has not finished a pass of, and a node that does not
// record accounts, read every row as on main.
func TestTheRuleWaitsForTheKindsFirstPass(t *testing.T) {
	e, vt := leftoverCast(t)
	old := vt.Add(-time.Hour)
	seedRowAt(t, e, unplacedFile, "file-old", "ownerUserId", userRef("member"), "", old, map[string]any{"name": "Old file", "status": "ready"})
	folderAt(t, e, "folder-old", "member", "", old, map[string]any{"name": "Old folder"})
	require.True(t, unplacedRuleConcept(unplacedFile), "precondition: the file kind is one the rule covers")

	// No progress row for files.
	require.True(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), rawRead(unplacedFile))["file-old"], "a kind with no finished pass reads as on main")
	require.True(t, gateAdmitsStored(t, e, ownerTwo(t, e)(), unplacedFile, "file-old"))
	// A first pass begun and not finished (verified_through NULL).
	seedVerifiedThrough(t, e, unplacedFile, time.Time{})
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.True(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), rawRead(unplacedFile))["file-old"], "a pass that has not finished judges nothing")
	// Finished: the same row is now a leftover.
	seedVerifiedThrough(t, e, unplacedFile, vt)
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.False(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), rawRead(unplacedFile))["file-old"], "control: once the pass finishes the row is cut")

	// A node that does not record accounts applies no rule.
	require.Equal(t, readByNone, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Old folder", "folder-old"), "control: recording on, the folder is cut")
	e.SetAccountStampingEnabled(false)
	require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Old folder", "folder-old"), "recording off, the folder reads as on main")
}

// TestRowsWithAnAccountAreUntouched: the rule decides only rows that record no
// account. A row the job assigned, in either spelling of the account, is left
// to every other rule.
func TestRowsWithAnAccountAreUntouched(t *testing.T) {
	e, vt := leftoverCast(t)
	old := vt.Add(-time.Hour)
	folderAt(t, e, "folder-self", "member", "self", old, map[string]any{"name": "Placed"})
	folderAt(t, e, "folder-self-canonical", "member", conceptAccountsAccount+":self", old, map[string]any{"name": "Placed too"})
	for _, id := range []string{"folder-self", "folder-self-canonical"} {
		require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Placed", id), "own2 reads %s", id)
	}
}

// unplacedRowsSelectedBySQL compiles the caller's rule for concept the way a
// read does and returns the bare ids, among stored, the compiled filter
// selects. The rule must compile: a page cut after the scan comes back short.
func unplacedRowsSelectedBySQL(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	filter, ok := e.tryCompileCombinedFilter(ctx, e.scopedUnplacedPredicate(ctx, concept), concept)
	require.True(t, ok, "the rule for %s must compile to one SQL filter", concept)
	ids := make([]string, 0, len(stored))
	for _, id := range stored {
		ids = append(ids, concept+":"+id)
	}
	var rows []memorynodes.MemoryNode
	q := e.database().NewSelect().Model(&rows).Where("concept = ?", concept).Where("id IN (?)", bun.In(ids))
	if filter.sql != "" {
		q = q.Where(filter.sql, filter.args...)
	}
	require.NoError(t, q.Scan(ctx))
	out := map[string]bool{}
	for _, row := range rows {
		out[BareShortId(row.ID)] = true
	}
	return out
}

// unplacedRowsAdmittedByTheGate is the bare ids, among stored, the rule's row
// half admits over each row as stored.
func unplacedRowsAdmittedByTheGate(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, id := range stored {
		row, found, err := authorityRow(context.Background(), e.database(), concept, id)
		require.NoError(t, err)
		require.True(t, found, "%s %s was not stored", concept, id)
		if unplacedRowAllowed(ctx, row) {
			out[id] = true
		}
	}
	return out
}

// TestTheSqlAndTheRowGateAgreeOnUnplacedRows holds the two halves of the rule
// to one answer over every shape a row's account takes, its age and its owner.
// A blank account, whitespace only, is no account in both (D1's concern 7: the
// SQL arm used to call it an account while the gate and the job did not, so a
// page of leftovers came back short).
func TestTheSqlAndTheRowGateAgreeOnUnplacedRows(t *testing.T) {
	e, vt := leftoverCast(t)
	accounts := []struct {
		name  string
		extra map[string]any
		tied  bool
	}{
		{"absent", nil, false},
		{"empty", map[string]any{"accountId": ""}, false},
		{"null", map[string]any{"accountId": nil}, false},
		{"blank", map[string]any{"accountId": "  \t"}, false},
		{"unicodeblank", map[string]any{"accountId": "\u00a0\u2003"}, false},
		{"self", map[string]any{"accountId": "self"}, true},
		{"paddedself", map[string]any{"accountId": " self "}, true},
	}
	ages := []struct {
		name  string
		at    time.Time
		fresh bool
	}{{"old", vt.Add(-time.Hour), false}, {"fresh", vt.Add(time.Minute), true}}
	owners := []string{"member", "client-owner"}

	var stored []string
	wantOwn2, wantMember := map[string]bool{}, map[string]bool{}
	for _, account := range accounts {
		for _, age := range ages {
			for _, owner := range owners {
				id := fmt.Sprintf("f-%s-%s-%s", account.name, age.name, owner)
				folderAt(t, e, id, owner, "", age.at, account.extra)
				stored = append(stored, id)
				if account.tied || age.fresh {
					wantOwn2[id] = true
					wantMember[id] = true
				} else if owner == "member" {
					wantMember[id] = true
				}
			}
		}
	}
	for _, reader := range []struct {
		name string
		ctx  func() context.Context
		want map[string]bool
	}{{"own2", ownerTwo(t, e), wantOwn2}, {"member", member(t, e), wantMember}} {
		sql := unplacedRowsSelectedBySQL(t, e, reader.ctx(), unplacedFolder, stored)
		gate := unplacedRowsAdmittedByTheGate(t, e, reader.ctx(), unplacedFolder, stored)
		require.Equal(t, sortedIDs(reader.want), sortedIDs(gate), "%s: the row half's verdicts", reader.name)
		require.Equal(t, sortedIDs(gate), sortedIDs(sql), "%s: the SQL selects exactly the rows the row half admits", reader.name)
	}
}

// TestAPageOfAKindWithLeftoverRowsComesBackFull holds the SQL half to the row
// gate on a page. Were the rule only in the gate, the newest ten rows would be
// mostly leftovers, the gate would drop them after the window was cut, and the
// short page would read as exhaustion. A fifth of the leftovers record a blank
// account. own2 is primary staff, so the client boundary leaves those out as
// well, as an account that is not one of theirs; a blank account is the rule's
// alone for a reader the boundary does not judge
// (TestAPageOfAnUndeclaredKindWithLeftoversComesBackFull).
//
// The read is the Concepts inspector's search (searchPage): no folder query of
// the tree leaves the owner open.
func TestAPageOfAKindWithLeftoverRowsComesBackFull(t *testing.T) {
	e, vt := leftoverCast(t)
	self := map[string]bool{}
	leftovers := 0
	for i := 0; i < 40; i++ {
		at := vt.Add(-time.Hour - time.Duration(i)*time.Minute)
		if i%8 == 0 || i%8 == 3 || i%8 == 5 {
			id := fmt.Sprintf("page-self-%02d", i)
			self[id] = true
			folderAt(t, e, id, "member", "self", at, map[string]any{"name": fmt.Sprintf("Page %02d", i)})
			continue
		}
		var extra map[string]any
		if leftovers%5 == 0 {
			extra = map[string]any{"accountId": "   "}
		}
		leftovers++
		folderAt(t, e, fmt.Sprintf("page-leftover-%02d", i), "member", "", at, mergeExtra(extra, map[string]any{"name": fmt.Sprintf("Page %02d", i)}))
	}
	require.Len(t, self, 15)
	require.Equal(t, 25, leftovers)

	first, next := searchPage(t, e, ownerTwo(t, e)(), unplacedFolder, "Page", "")
	require.Len(t, first, 10, "a full first page: the leftovers were cut in SQL, before the window")
	require.NotEmpty(t, next, "a full page continues")
	second, after := searchPage(t, e, ownerTwo(t, e)(), unplacedFolder, "Page", next)
	require.Len(t, second, 5, "the rest of the rows under the primary account")
	require.Empty(t, after, "and then the read is exhausted")
	for _, id := range append(first, second...) {
		require.True(t, self[id], "%s is not a row under the primary account", id)
		delete(self, id)
	}
	require.Empty(t, self, "every row under the primary account once")
}

func mergeExtra(first, second map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range second {
		out[key] = value
	}
	for key, value := range first {
		out[key] = value
	}
	return out
}

// TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly: a kind that declares no
// tier has no owner arm, so its leftovers are the primary owner's and the
// cluster's alone (D1's concern 9 names the kinds). Without the rule everybody
// reads every attachment, so each refusal below is the rule's.
//
// And the cache: an undeclared kind folds no caller into its key, so two
// readers the rule binds share an entry, as on main, and a reader it exempts
// never shares one with them. No read of the tree is bound to attachments, so
// that half is measured on another undeclared ruled kind, v1:data:record, read
// through recordsByState.
func TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly(t *testing.T) {
	e, vt := leftoverCast(t)
	require.Nil(t, rowAuthzDeclFor(unplacedAttachment), "the attachment kind declares no tier")
	attachment := func(id, name string, at time.Time) {
		seedRowAt(t, e, unplacedAttachment, id, "uploadedBy", "member", "", at, map[string]any{
			"fileName": name, "blobUrl": "https://example.test/" + id, "mimeType": "text/plain", "status": "ready",
		})
	}
	attachment("att-leftover", "Attached old", vt.Add(-time.Hour))
	attachment("att-fresh", "Attached new", vt.Add(time.Minute))

	require.Equal(t, readByAll, readEveryWay(t, e, primaryOwner(t, e), unplacedAttachment, "Attached", "att-leftover"), "the primary owner")
	for name, ctx := range theCluster() {
		require.True(t, rootsVisibleTo(t, e, ctx(), rawRead(unplacedAttachment))["att-leftover"], "%s reads the leftover", name)
		require.True(t, gateAdmitsStored(t, e, ctx(), unplacedAttachment, "att-leftover"), "the gate admits %s", name)
	}
	for name, ctx := range map[string]func() context.Context{"member": member(t, e), "own2": ownerTwo(t, e), "a developer": developer(t, e)} {
		require.Equal(t, readByNone, readEveryWay(t, e, ctx, unplacedAttachment, "Attached", "att-leftover"), "%s reads the leftover", name)
		require.Equal(t, readByAll, readEveryWay(t, e, ctx, unplacedAttachment, "Attached", "att-fresh"), "%s reads the fresh attachment", name)
	}

	// The cache, over records.
	seedVerifiedThrough(t, e, unplacedRecord, vt)
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.Nil(t, rowAuthzDeclFor(unplacedRecord), "the record kind declares no tier")
	record := func(id string, at time.Time) {
		seedRowAt(t, e, unplacedRecord, id, "importedBy", "member", "", at, map[string]any{
			"active": true, "validationState": "draft", "data": map[string]any{}, "label": id,
			"recordType": "vehicle", "partitionId": "p1", "importSource": "manual",
		})
	}
	record("record-leftover", vt.Add(-time.Hour))
	record("record-fresh", vt.Add(time.Minute))
	const call = `query recordsByState()`
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("recordsByState", true) }

	system := rootsVisibleTo(t, e, auth.ContextWithSystemActor(context.Background(), "unplaced-reads"), call)
	require.True(t, system["record-leftover"] && system["record-fresh"], "precondition: the cluster reads both, and its read fills an entry")
	before := hits()
	memberRead := rootsVisibleTo(t, e, member(t, e)(), call)
	require.False(t, memberRead["record-leftover"], "the cluster's answer is not served to a reader the rule binds")
	require.True(t, memberRead["record-fresh"])
	require.Equal(t, before, hits(), "the member's read is a miss: its key is not the cluster's")
	strangerRead := rootsVisibleTo(t, e, stranger(t, e)(), call)
	require.False(t, strangerRead["record-leftover"])
	require.True(t, strangerRead["record-fresh"])
	require.Equal(t, before+1, hits(), "the member's and the stranger's reads share one cache entry, as on main")
}

// TestALiveEventOfAnUnplacedRowIsAFreshVersion: subscriptions do not apply the
// rule, on purpose. A live event carries a version written now, after every
// finished pass began, so the rule would admit it anyway. The next read of the
// row admits it too, until the job's next pass judges it.
func TestALiveEventOfAnUnplacedRowIsAFreshVersion(t *testing.T) {
	e, _ := leftoverCast(t)
	written := time.Now().UTC().Truncate(time.Microsecond)
	folderAt(t, e, "folder-live", "member", "", written, map[string]any{"name": "Live"})
	row, found, err := authorityRow(context.Background(), e.database(), unplacedFolder, "folder-live")
	require.NoError(t, err)
	require.True(t, found)

	base := ownSessionContext(t, context.Background(), "own2", auth.RoleOwner)
	access, _ := auth.AccessFromContext(base)
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(e.SubscriptionRankContext(base), access, unplacedFolder, row.ID, row.Payload),
		"a live event of a row with no account, written now, reaches a reader the rule binds")
	require.Equal(t, readByAll, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Live", "folder-live"), "and so does the next read")

	// The job's next pass looks past it and leaves it with no account.
	seedVerifiedThrough(t, e, unplacedFolder, written.Add(time.Hour))
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.Equal(t, readByNone, readEveryWay(t, e, ownerTwo(t, e), unplacedFolder, "Live", "folder-live"),
		"once a pass has judged it, the row is a leftover")
}

// folderScans is how many statements a read on ctx issues that scan the
// folder kind: none when the result cache answers it.
func folderScans(t *testing.T, e *MemQLEngine, ctx context.Context, call string) (map[string]bool, int) {
	t.Helper()
	logStatements(e.database())
	log := &statementLog{}
	res, err := e.Execute(context.WithValue(ctx, statementLogKey{}, log), call)
	require.NoError(t, err, "%s", call)
	out := map[string]bool{}
	for _, id := range res.Bundle.GetRootIds() {
		out[BareShortId(id)] = true
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	scans := 0
	for _, statement := range log.statements {
		if strings.Contains(statement, "'"+unplacedFolder+"'") {
			scans++
		}
	}
	return out, scans
}

// TestTheCacheKeyMovesWithTheJobsProgress: a result read before the job's pass
// judged a row is not the answer after it, on the node that read the pass.
//
//   - a bound read keys its kind's cut (planCacheSignature's `unplaced:` term),
//     so the read after the pass misses;
//   - a raw read names no node to key, and an expansion reaches kinds its plan
//     does not name, so this node evicts what it cached of a kind whose cut it
//     has just seen move (refreshUnplacedRowState).
func TestTheCacheKeyMovesWithTheJobsProgress(t *testing.T) {
	e, vt := leftoverCast(t)
	written := vt.Add(time.Minute)

	t.Run("a raw read", func(t *testing.T) {
		folderAt(t, e, "folder-cached", "member", "", written, map[string]any{"name": "Cached"})
		ids, scans := folderScans(t, e, ownerTwo(t, e)(), rawRead(unplacedFolder))
		require.True(t, ids["folder-cached"], "own2 reads the fresh folder")
		require.NotZero(t, scans, "the first read scans")
		ids, scans = folderScans(t, e, ownerTwo(t, e)(), rawRead(unplacedFolder))
		require.True(t, ids["folder-cached"])
		require.Zero(t, scans, "precondition: the second read is answered from the cache")

		seedVerifiedThrough(t, e, unplacedFolder, written.Add(time.Hour))
		require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
		ids, scans = folderScans(t, e, ownerTwo(t, e)(), rawRead(unplacedFolder))
		require.NotZero(t, scans, "the read after the pass misses the cache")
		require.False(t, ids["folder-cached"], "and returns nothing of the row the pass judged")
	})

	t.Run("a bound read", func(t *testing.T) {
		seedVerifiedThrough(t, e, unplacedWorkspace, vt)
		require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
		seedRowAt(t, e, unplacedWorkspace, "workspace-cached", "ownerUserId", userRef("member"), "", written, map[string]any{
			"runId": "v1:work:run:run-cached", "status": "provisioned", "storageRoot": "/var/lib/memql/workbenches/run-cached",
		})
		const call = `query allWorkspaces()`
		hits := func() float64 { return metrics.ResultCacheQueryReadValue("allWorkspaces", true) }
		require.True(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), call)["workspace-cached"], "own2 reads the fresh workspace")
		before := hits()
		require.True(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), call)["workspace-cached"])
		require.Equal(t, before+1, hits(), "precondition: the second read is answered from the cache")

		seedVerifiedThrough(t, e, unplacedWorkspace, written.Add(time.Hour))
		require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
		before = hits()
		require.False(t, rootsVisibleTo(t, e, ownerTwo(t, e)(), call)["workspace-cached"], "the read after the pass returns nothing of the row")
		require.Equal(t, before, hits(), "and was not answered from the cache")
	})
}

// TestTheBoundReadsKeyNamesItsKindsCut is the key itself, apart from what the
// node evicts: the signature of one bound read by one reader changes when the
// cut of its kind moves, and carries no term for a reader the rule exempts.
func TestTheBoundReadsKeyNamesItsKindsCut(t *testing.T) {
	e, vt := leftoverCast(t)
	plan, err := e.parseWithFunctions(`query libraryFolders()`, e.functions, nil, false)
	require.NoError(t, err)
	require.True(t, treeHasUnplacedRule(plan.Root), "precondition: the read carries the rule's node")

	key := func(ctx context.Context) string {
		return e.planCacheSignature(contextWithAccountScopeMemo(ctx, e), plan)
	}
	reader := ownSessionContext(t, context.Background(), "own2", auth.RoleOwner)
	before := key(reader)
	require.Contains(t, before, "unplaced:", "a reader the rule binds")
	require.Contains(t, before, unplacedFolder+"="+unplacedCut(vt).Format(time.RFC3339Nano), "the key names the cut the SQL compares")
	require.NotContains(t, key(ownSessionContext(t, context.Background(), "primary-owner", auth.RoleOwner)), "unplaced:", "the primary owner gets no term")
	require.NotContains(t, key(auth.ContextWithSystemActor(context.Background(), "unplaced-reads")), "unplaced:", "nor does the cluster")

	seedVerifiedThrough(t, e, unplacedFolder, vt.Add(time.Minute))
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	require.NotEqual(t, before, key(reader), "the key moves with the job's progress")

	e.SetAccountStampingEnabled(false)
	require.NotContains(t, key(reader), "unplaced:", "a node that applies no rule keys every read as on main")
}

// TestAReadDecidedOnAnOlderStateIsNotCached: a request takes the rule's state
// once, at its first use. When the node reads a newer pass while the request
// is still running, the rows the request decided on the older state are not
// cached for the requests after it, which would be served them under the same
// key (a raw read names no kind's cut).
func TestAReadDecidedOnAnOlderStateIsNotCached(t *testing.T) {
	e, vt := leftoverCast(t)
	written := vt.Add(time.Minute)
	folderAt(t, e, "folder-racing", "member", "", written, map[string]any{"name": "Racing"})

	late := ownSession(t, e, "own2", auth.RoleOwner)
	e.unplacedStateFor(late) // the request's first use: it decides on this state
	seedVerifiedThrough(t, e, unplacedFolder, written.Add(time.Hour))
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))

	ids, _ := folderScans(t, e, late, rawRead(unplacedFolder))
	require.True(t, ids["folder-racing"], "precondition: the request decides on the state it took first")
	ids, scans := folderScans(t, e, ownerTwo(t, e)(), rawRead(unplacedFolder))
	require.NotZero(t, scans, "the next request is not answered from what the older one decided")
	require.False(t, ids["folder-racing"])
}

// TestAReadPinnedToTheCallerKeepsItsShape: a read that requires the owner field
// to be the caller returns only the caller's own rows, which the rule's owner
// arm admits, so the node lowers to true for that read (the fold). Without it
// the owner-scoped scan shapes would see a disjunction they cannot decide.
func TestAReadPinnedToTheCallerKeepsItsShape(t *testing.T) {
	e, vt := leftoverCast(t)
	seedRowAt(t, e, unplacedNote, "note-leftover", "ownerUserId", userRef("member"), "", vt.Add(-time.Hour), map[string]any{"title": "Mine", "body": "Old"})
	notes := func() ([]string, map[string]bool) {
		t.Helper()
		logStatements(e.database())
		log := &statementLog{}
		res, err := e.Execute(context.WithValue(ContextWithFreshRead(member(t, e)()), statementLogKey{}, log), `query notes()`)
		require.NoError(t, err)
		ids := map[string]bool{}
		for _, id := range res.Bundle.GetRootIds() {
			ids[BareShortId(id)] = true
		}
		log.mu.Lock()
		defer log.mu.Unlock()
		var scans []string
		for _, statement := range log.statements {
			if strings.Contains(statement, "'"+unplacedNote+"'") {
				scans = append(scans, statement)
			}
		}
		return scans, ids
	}
	_, inForce := e.unplacedRuleApplies(member(t, e)(), unplacedNote)
	require.True(t, inForce, "precondition: the rule is in force for notes")
	require.IsType(t, &LogicalExpression{}, e.scopedUnplacedPredicate(member(t, e)(), unplacedNote), "precondition: the rule binds the member")

	on, ids := notes()
	require.True(t, ids["note-leftover"], "the member reads their own leftover note")
	require.NotEmpty(t, on)
	e.SetAccountStampingEnabled(false)
	off, _ := notes()
	require.Equal(t, off, on, "the owner's own read compiles to the SQL it compiles to with the rule off")
}

// TestAnotherReplicaCutsAfterItsRefresh: each node decides on its own copy of
// the job's progress. A replica that has not read a pass answers as the
// cluster did before it, never more strictly, and cuts the row at its next
// refresh, with nothing cached from before standing in the way.
func TestAnotherReplicaCutsAfterItsRefresh(t *testing.T) {
	a, b := unplacedReplicas(t)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	vt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	folderAt(t, a, "folder-replica", "member", "", vt.Add(-time.Hour), map[string]any{"name": "Replica"})
	seedVerifiedThrough(t, a, unplacedFolder, vt)
	require.NoError(t, a.refreshUnplacedRowState(context.Background(), a.database()))

	require.Equal(t, readByNone, readEveryWay(t, a, ownerTwo(t, a), unplacedFolder, "Replica", "folder-replica"), "A has read the pass")
	require.Equal(t, readByAll, readEveryWay(t, b, ownerTwo(t, b), unplacedFolder, "Replica", "folder-replica"), "B has not, and answers as before")
	require.NoError(t, b.refreshUnplacedRowState(context.Background(), b.database()))
	require.Equal(t, readByNone, readEveryWay(t, b, ownerTwo(t, b), unplacedFolder, "Replica", "folder-replica"), "B cuts the row at its next refresh")
}

// TestSharedStatedAndClusterKindsReadAsBefore: the kinds the rule leaves alone
// read every row as on main, even with the job's progress for them in the
// table. A shared kind's rows with no account are the cluster's for everybody,
// a stated kind's absent account keeps its own meaning, and a cluster-wide
// kind has no account at all. Each read is compared with the same read on a
// node that applies no rule.
func TestSharedStatedAndClusterKindsReadAsBefore(t *testing.T) {
	e, vt := leftoverCast(t)
	old := vt.Add(-time.Hour)
	const skill, node = "v1:skills:skill", "v1:cluster:node"
	for _, kind := range []string{skill, conceptPlatformSite, node} {
		require.False(t, unplacedRuleConcept(kind), "precondition: the rule does not cover %s", kind)
		seedVerifiedThrough(t, e, kind, vt)
	}
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	seedRowAt(t, e, skill, "skill-seeded", "", "", "", old, map[string]any{"name": "Seeded", "slug": "seeded", "description": "Cluster", "active": true})
	seedRowAt(t, e, conceptPlatformSite, "site-untied", "ownerUserId", "member", "", old, map[string]any{
		"title": "Untied", "hostname": "site-untied.example.test", "status": "live", "kind": "spa", "bundleRef": "blob://sites/site-untied/v1/",
	})
	seedRowAt(t, e, node, "node-old", "", "", "", old, map[string]any{"nodeType": "bff", "address": "node-old:50051", "health": "healthy"})

	type read struct {
		name    string
		ctx     func() context.Context
		concept string
		id      string
	}
	reads := []read{
		{"a viewer reads a seeded skill", member(t, e), skill, "skill-seeded"},
		{"own2 reads a seeded skill", ownerTwo(t, e), skill, "skill-seeded"},
		{"the site's owner reads it", member(t, e), conceptPlatformSite, "site-untied"},
		{"own2 reads the site", ownerTwo(t, e), conceptPlatformSite, "site-untied"},
		{"the primary owner reads a node", primaryOwner(t, e), node, "node-old"},
		{"own2 reads a node", ownerTwo(t, e), node, "node-old"},
	}
	answer := func(r read) [2]bool {
		return [2]bool{rootsVisibleTo(t, e, r.ctx(), rawRead(r.concept))[r.id], gateAdmitsStored(t, e, r.ctx(), r.concept, r.id)}
	}
	inForce := map[string][2]bool{}
	for _, r := range reads {
		inForce[r.name] = answer(r)
	}
	require.Equal(t, [2]bool{true, true}, inForce["a viewer reads a seeded skill"], "control: the reads measure something")
	require.Equal(t, [2]bool{true, true}, inForce["own2 reads the site"], "control: the reads measure something")
	e.SetAccountStampingEnabled(false)
	for _, r := range reads {
		require.Equal(t, answer(r), inForce[r.name], "%s, as on a node that applies no rule", r.name)
	}
}

// TestAnAccountOfWhitespaceIsNoAccountInSqlAsInGo is D1's concern 7 alone: the
// everyAccount arm, the account grant's test of a tied row and the rule's
// first arm, asked of every rune strings.TrimSpace removes, one at a time and
// together, and of an account padded with them. SQL and Go answer each alike.
func TestAnAccountOfWhitespaceIsNoAccountInSqlAsInGo(t *testing.T) {
	e := boundaryCast(t)
	tied := &accountScopeMatch{field: accountField, everyAccount: true}
	values := map[string]string{"all": accountBlankRunes, "padded": accountBlankRunes + "self" + accountBlankRunes}
	for _, r := range accountBlankRunes {
		values[fmt.Sprintf("u%04x", r)] = string(r)
	}
	var stored []string
	want := map[string]bool{}
	for name, value := range values {
		id := "blank-" + name
		folderAt(t, e, id, "member", "", time.Now(), map[string]any{"accountId": value})
		stored = append(stored, id)
		want[id] = accountValueIsTied(value)
	}
	require.True(t, want["blank-padded"], "control: an account padded with blanks is an account")
	require.False(t, want["blank-all"])

	ctx := context.Background()
	filter, ok := e.tryCompileCombinedFilter(ctx, tied, unplacedFolder)
	require.True(t, ok)
	ids := make([]string, 0, len(stored))
	for _, id := range stored {
		ids = append(ids, unplacedFolder+":"+id)
	}
	var rows []memorynodes.MemoryNode
	require.NoError(t, e.database().NewSelect().Model(&rows).Where("concept = ?", unplacedFolder).Where("id IN (?)", bun.In(ids)).Where(filter.sql, filter.args...).Scan(ctx))
	selected := map[string]bool{}
	for _, row := range rows {
		selected[BareShortId(row.ID)] = true
	}
	for _, id := range stored {
		row, found, err := authorityRow(ctx, e.database(), unplacedFolder, id)
		require.NoError(t, err)
		require.True(t, found)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(row.Payload, &payload))
		require.Equal(t, want[id], accountScopeMatchesNode(row, tied, map[string]map[string]any{}), "%s: the Go twin", id)
		require.Equal(t, want[id], selected[id], "%s (%q): the SQL arm answers what Go answers", id, payload[accountField])
	}
	keys := make([]string, 0, len(values))
	for name := range values {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	t.Logf("checked %d values: %v", len(keys), keys)
}

// THE TWO NEWEST READ PATHS. A read that pins one row id is scanned through
// memql_latest_node, and one that requires a field a lookup serves enumerates
// its ids from the lookup (B2's report, "How the boundary holds on the one-row
// and lookup paths"). Both apply the whole compiled filter to what they find,
// so the rule's node holds there as on the enumeration it replaced. The two
// reads below are @serverOnly, so the reader carries internal origin, which
// lifts nothing of the rule for a person.

func TestAOneRowReadOfALeftoverIsCutByItsOwnScan(t *testing.T) {
	e, vt := leftoverCast(t)
	const content = "v1:commerce:productContent"
	require.True(t, unplacedRuleConcept(content), "precondition: a ruled kind on the cluster-owner tier")
	seedVerifiedThrough(t, e, content, vt)
	require.NoError(t, e.refreshUnplacedRowState(context.Background(), e.database()))
	for id, at := range map[string]time.Time{"pc-leftover": vt.Add(-time.Hour), "pc-fresh": vt.Add(time.Minute)} {
		seedRowAt(t, e, content, id, "", "", "", at, map[string]any{"storeId": "v1:shopify:store:unplaced", "productGid": "gid://shopify/Product/" + id, "status": "draft"})
	}
	logStatements(e.database())
	read := func(ctx context.Context, id string) ([]string, []string) {
		t.Helper()
		full := content + ":" + id
		res, statements := readNaming(t, e, auth.ContextWithInternalOrigin(ctx), full,
			fmt.Sprintf(`query productContentForPropagation(rowId: %s)`, langparser.QuoteString(id)))
		requireFunctionScan(t, statements, full, "")
		return res.Bundle.GetRootIds(), statements
	}

	roots, statements := read(ownerTwo(t, e)(), "pc-leftover")
	require.Empty(t, roots, "own2 reads no leftover through the one-row path")
	require.Len(t, statements, 1, "the refusal is the scan's own WHERE clause: no candidate came back to be rechecked")
	roots, _ = read(ownerTwo(t, e)(), "pc-fresh")
	require.Equal(t, []string{content + ":pc-fresh"}, roots, "control: own2 reads a fresh row through the same path")
	roots, _ = read(primaryOwner(t, e)(), "pc-leftover")
	require.Equal(t, []string{content + ":pc-leftover"}, roots, "the primary owner reads the leftover through the same path")
	e.SetAccountStampingEnabled(false)
	roots, _ = read(ownerTwo(t, e)(), "pc-leftover")
	require.Equal(t, []string{content + ":pc-leftover"}, roots, "control: with the rule off, own2 reads it through the same path")
}

// The shared engine rather than a hierarchy fixture: the lookup table and the
// triggers that fill it exist only in the public schema. The readers are named
// with a suffix of their own, and a second owner-role person keeps either of
// them from being the one owner-role user the primary account may stand for.
func TestALookupReadOfLeftoversIsCutInTheLookup(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	hook := &latestPlanCapture{}
	db.AddQueryHook(hook)
	const run = "v1:work:run"
	sfx := uniqueSuffix("unplaced-lookup")
	reader, other := "unplaced-reader-"+sfx, "unplaced-other-"+sfx
	seedPrincipal(t, eng, reader, auth.RoleOwner)
	seedPrincipal(t, eng, other, auth.RoleOwner)
	vt := recordAccountsAndJudge(t, eng, run)
	leftover, fresh := "run-leftover-"+sfx, "run-fresh-"+sfx
	for id, at := range map[string]time.Time{leftover: vt.Add(-time.Hour), fresh: vt.Add(time.Minute)} {
		seedRowAt(t, eng, run, id, "ownerUserId", "", "", at, map[string]any{"automationName": "reviseLibraryDocument", "status": "succeeded", "goalId": ""})
	}
	ctx := func() context.Context {
		return auth.ContextWithInternalOrigin(ownSession(t, eng, reader, auth.RoleOwner))
	}
	require.False(t, eng.unplacedReaderExempt(ctx()), "precondition: the reader is not the primary owner")
	const query = `query workRunsForAutomation(automationName: "reviseLibraryDocument")`
	ours := func(result *ExecuteResult) []string {
		out := []string{}
		for _, id := range result.Bundle.GetRootIds() {
			if bare := BareShortId(id); bare == leftover || bare == fresh {
				out = append(out, bare)
			}
		}
		sort.Strings(out)
		return out
	}
	for _, place := range []struct {
		name  string
		state *memorynodes.LookupTableState
	}{{"the lookup index, before the switch", nil}, {"the lookup table, after it", allLookupKeysReady()}} {
		eng.SetLookupTableState(place.state)
		result, scans := capturedScans(t, eng, hook, ctx(), query)
		require.NotEmpty(t, scans, "%s", place.name)
		if place.state != nil {
			require.Contains(t, scans[0], "memory_lookup", "%s: the read must enumerate its ids through the lookup", place.name)
		}
		require.Equal(t, []string{fresh}, ours(result), "%s: the fresh run, and not the leftover", place.name)
		collapsed, _ := collapsedScans(t, eng, hook, ctx(), query)
		require.Equal(t, ours(collapsed), ours(result), "%s: the lookup returns what the concept-wide collapse returns", place.name)
	}
	eng.SetAccountStampingEnabled(false)
	result, _ := capturedScans(t, eng, hook, ctx(), query)
	require.Equal(t, []string{fresh, leftover}, sortedStrings(ours(result)), "control: with the rule off, the reader reads both")
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// TestAnExpansionReachesNoLeftover: graph expansion has no filter, so the rule
// is the traversal gate's (admitRowAuthzTraversal). A fresh folder own2 reads
// expands to its parent, a leftover, which the bundle does not hold, nor an
// edge naming it.
func TestAnExpansionReachesNoLeftover(t *testing.T) {
	e, vt := leftoverCast(t)
	folderAt(t, e, "folder-parent", "member", "", vt.Add(-time.Hour), map[string]any{"name": "Parent"})
	folderAt(t, e, "folder-child", "member", "", vt.Add(time.Minute), map[string]any{"name": "Child", "parentFolderId": unplacedFolder + ":folder-parent"})
	call := fmt.Sprintf(`concept==%s && payload.name==%s`, langparser.QuoteString(unplacedFolder), langparser.QuoteString("Child"))
	read := func() (nodes, edges map[string]bool) {
		t.Helper()
		res, err := e.Execute(ownerTwo(t, e)(), call)
		require.NoError(t, err)
		nodes, edges = map[string]bool{}, map[string]bool{}
		for _, n := range res.Bundle.GetNodes() {
			nodes[BareShortId(n.GetId())] = true
		}
		for _, edge := range res.Bundle.GetEdges() {
			edges[BareShortId(edge.GetFromId())] = true
			edges[BareShortId(edge.GetToId())] = true
		}
		return nodes, edges
	}
	nodes, edges := read()
	require.True(t, nodes["folder-child"], "own2 reads the fresh child")
	require.False(t, nodes["folder-parent"], "the expansion does not reach the leftover parent")
	require.False(t, edges["folder-parent"], "nor does an edge name it")

	e.SetAccountStampingEnabled(false)
	nodes, _ = read()
	require.True(t, nodes["folder-parent"], "control: with the rule off the expansion reaches the parent, so the cut above is the rule's")
}

// TestAPageOfAnUndeclaredKindWithLeftoversComesBackFull is the page test for a
// kind that declares no tier, whose plan carries the rule's node on its root
// alone (enforceRowAuthzOnPlan). A client's own member reads records, newest
// first, in pages of ten.
//
// It is also D1's concern 7 on a page. Every third leftover records a blank
// account, whitespace only, which is no account to the rule, and the client
// boundary does not judge the member, so the rule alone decides those rows.
// The scan's window is held to the page: a scan widens its window until the
// post-filter fills the page (executeCombinedFilterQuery), so with the default
// ceiling rows the SQL selected and the post-filter dropped would cost only
// scanning. At ten, a blank account the SQL called an account while Go called
// it none comes back as a short page.
func TestAPageOfAnUndeclaredKindWithLeftoversComesBackFull(t *testing.T) {
	e := boundaryCast(t)
	vt := recordAccountsAndJudge(t, e, unplacedRecord)
	placed := map[string]bool{}
	leftovers := 0
	for i := 0; i < 40; i++ {
		at := vt.Add(-time.Hour - time.Duration(i)*time.Minute)
		id, account := fmt.Sprintf("record-leftover-%02d", i), ""
		payload := map[string]any{
			"active": true, "validationState": "draft", "data": map[string]any{}, "label": id,
			"recordType": "vehicle", "partitionId": "unplaced-pages", "importSource": "manual",
		}
		if i%8 == 0 || i%8 == 3 || i%8 == 5 {
			id, account = fmt.Sprintf("record-placed-%02d", i), "self"
			payload["label"] = id
			placed[id] = true
		} else {
			if leftovers%3 == 0 {
				payload["accountId"] = " \u00a0\t"
			}
			leftovers++
		}
		seedRowAt(t, e, unplacedRecord, id, "importedBy", "member", account, at, payload)
	}
	require.Equal(t, 25, leftovers)
	e.config.MaxWindow = 10
	page := func(cursor string) ([]string, string) {
		t.Helper()
		res, err := e.Execute(ContextWithCursor(member(t, e)(), cursor), `query recordsByState(partitionId: "unplaced-pages")`)
		require.NoError(t, err)
		ids := []string{}
		for _, id := range res.Bundle.GetRootIds() {
			ids = append(ids, BareShortId(id))
		}
		return ids, res.GetMeta().Cursor
	}
	first, next := page("")
	require.Len(t, first, 10, "a full first page: the leftovers were cut in SQL, before the window")
	require.NotEmpty(t, next)
	second, after := page(next)
	require.Len(t, second, 5)
	require.Empty(t, after)
	for _, id := range append(first, second...) {
		require.True(t, placed[id], "%s is not a placed record", id)
		delete(placed, id)
	}
	require.Empty(t, placed, "every placed record once")
}

// TestAKindTheBoundaryLeavesOutCarriesTheRuleAlone: the v1:calendar:* kinds
// are ruled although the client boundary leaves them out, so a read of one
// carries the rule's node and no other account node. It must still be
// lowered (a symbolic node that reached the SQL compiler would refuse the
// read), and the owner's own read, pinned to them, keeps its SQL.
func TestAKindTheBoundaryLeavesOutCarriesTheRuleAlone(t *testing.T) {
	e := boundaryCast(t)
	const event = "v1:calendar:calendarEvent"
	require.True(t, unplacedRuleConcept(event))
	require.False(t, accountContentConcept(event), "precondition: the boundary leaves the kind out")
	vt := recordAccountsAndJudge(t, e, event)
	seedRowAt(t, e, event, "event-leftover", "ownerUserId", userRef("member"), "", vt.Add(-time.Hour), map[string]any{
		"title": "Dentist", "startsAt": "2026-12-01T10:00:00Z", "source": "native",
	})
	call := `query upcomingEvents(windowStart: "2026-11-30T00:00:00Z", windowEnd: "2026-12-02T00:00:00Z")`
	events := func() ([]string, map[string]bool) {
		t.Helper()
		logStatements(e.database())
		log := &statementLog{}
		res, err := e.Execute(context.WithValue(ContextWithFreshRead(member(t, e)()), statementLogKey{}, log), call)
		require.NoError(t, err, "the owner's read of a kind that carries the rule's node alone")
		ids := map[string]bool{}
		for _, id := range res.Bundle.GetRootIds() {
			ids[BareShortId(id)] = true
		}
		log.mu.Lock()
		defer log.mu.Unlock()
		var scans []string
		for _, statement := range log.statements {
			if strings.Contains(statement, "'"+event+"'") {
				scans = append(scans, statement)
			}
		}
		return scans, ids
	}
	on, ids := events()
	require.True(t, ids["event-leftover"], "the member reads their own leftover event")
	e.SetAccountStampingEnabled(false)
	off, _ := events()
	require.Equal(t, off, on, "the owner's pinned read compiles as it does with the rule off")
}
