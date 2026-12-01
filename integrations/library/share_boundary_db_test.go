package library

// The client boundary on a Library share (client approval design, step 1;
// client approval step 1, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md),
// on the share fixture of share_db_test.go: a real database, and two engines
// standing in for two replicas. Every share is made on one and opened on the
// other.
//
// A share does not cross the boundary. A file recorded under a client account
// is not shared with a primary person that account has not added: a direct
// share is refused before anything is written, a group share leaves that
// member out, and opening a shared file asks again, so a recipient the account
// removes stops opening it.
//
// The cast, beside the share fixture's own people:
//
//	dev      developer (share fixture)   primary staff, in no account
//	ada      admin (share fixture)       primary staff, in no account
//	keeper   viewer                      owns the client accounts acme and beta
//	m1, m2   writer                      a client's own people, in acme
//	o1       writer                      a client's own person, in beta
//
// and five groups of kind account: acme's own (acct-<acme>: m1, m2) and beta's
// own (acct-<beta>: o1), where an approved membership places a person, and
// team (m1, m2, dev), staff (m1, dev, ada) and across (m1, o1). The brief is
// m1's file, recorded under acme with its index row; account recording is off
// in tests, so both rows are planted with the account.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/library/sharestore"
)

type boundaryShareFixture struct {
	*shareFixture
	acme        string // bare account id
	team, staff string // bare group ids
	// brief is m1's file under acme: its artifact.
	brief string
}

// boundaryRoles is the cast's role, on their user row and on their calls.
var boundaryRoles = map[string]auth.Role{
	"keeper": auth.RoleReader, "m1": auth.RoleWriter, "m2": auth.RoleWriter, "o1": auth.RoleWriter,
}

func newBoundaryShareFixture(t *testing.T) *boundaryShareFixture {
	t.Helper()
	f := newRevisionDB(t)
	if f == nil {
		return nil
	}
	x := &boundaryShareFixture{shareFixture: newShareFixture(t, f)}
	for _, person := range []string{"keeper", "m1", "m2", "o1"} {
		x.ids[person] = x.prefix + "-" + person
		x.insert("v1:identity:user", "v1:identity:user:"+x.ids[person], map[string]any{
			"active": true, "displayName": x.name(person), "primaryEmail": x.ids[person] + "@example.test", "role": string(boundaryRoles[person]),
		})
	}
	x.acme = x.clientAccount("acme", "m1", "m2")
	x.clientAccount("beta", "o1")
	x.team = x.groupOf("team", "m1", "m2", "dev")
	x.staff = x.groupOf("staff", "m1", "dev", "ada")
	// across puts o1 in m1's directory: an organization they share.
	x.groupOf("across", "m1", "o1")
	x.brief = x.fileUnder("m1", "acme-brief.txt", "the client's brief", x.acme)
	return x
}

// clientAccount writes a client account keeper owns, its own group
// (acct-<account>) with members in it, and answers the account's bare id.
func (x *boundaryShareFixture) clientAccount(name string, members ...string) string {
	x.t.Helper()
	account := x.prefix + "-" + name
	ref := "v1:accounts:account:" + account
	x.insert("v1:accounts:account", ref, map[string]any{
		"ownerUserId": x.ids["keeper"], "name": name + " " + x.prefix, "status": "active",
		"domainStatus": "unverified", "allowedApps": []string{"app:users", "app:accounts"},
	})
	group := "v1:identity:group:acct-" + account
	x.insert("v1:identity:group", group, map[string]any{
		"ownerUserId": "", "name": name + " " + x.prefix, "kind": "account", "status": "active", "accountId": ref,
	})
	for _, person := range members {
		x.member(group, person)
	}
	return account
}

// groupOf writes a group of kind account with members in it, and answers its
// bare id: a group the directory offers a member who is in it.
func (x *boundaryShareFixture) groupOf(name string, members ...string) string {
	group := x.group(name, "account")
	for _, person := range members {
		x.member(group, person)
	}
	return memql.BareShortId(group)
}

// place writes person's membership of account's own group, approved by the
// account's owner: the account has added them, at role. A status of
// "removed" is the account taking them out again, as a new version.
func (x *boundaryShareFixture) place(account, person string, role auth.AccountRole, status string) {
	x.t.Helper()
	x.insert("v1:identity:groupMembership", "v1:identity:groupMembership:acct-"+account+"-"+x.ids[person], map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + x.ids[person],
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": status,
		"organizationRole": string(role), "addedBy": x.ids["keeper"], "clientApprovedBy": x.ids["keeper"],
	})
}

// fileUnder puts a file in person's Library and records it, and its index row,
// under account ("" records neither), as the account stamp would once account
// recording is on. It answers the artifact's bare id.
func (x *boundaryShareFixture) fileUnder(person, name, body, account string) string {
	x.t.Helper()
	artifact := x.file(x.person(person), person, name, body)
	if account != "" {
		file := memql.BareShortId(asString(x.rows(x.f.engine, x.person(person), "libraryArtifactById", map[string]any{"artifactId": artifact})[0]["sourceConceptRef"]))
		x.recordUnder("v1:library:file", file, map[string]any{"accountId": "v1:accounts:account:" + account})
		x.recordUnder("v1:library:artifact", artifact, map[string]any{"accountId": "v1:accounts:account:" + account})
	}
	return artifact
}

// person is one of the cast's calls, at the role on their row.
func (x *boundaryShareFixture) person(p string) context.Context {
	if role, ok := boundaryRoles[p]; ok {
		return x.as(p, role)
	}
	return x.as(p, shareRoles[p])
}

func (x *boundaryShareFixture) shareWithGroup(lib *Integration, sharer, artifact, group string) (map[string]any, error) {
	return x.shareWith(lib, x.person(sharer), map[string]any{"artifactId": artifact, "recipientGroupId": group, "days": 7})
}

// written counts the share and notice rows stored for artifact, any version
// and whoever wrote them: what a refusal must leave as it found.
func (x *boundaryShareFixture) written(artifact string) (shares, notices int) {
	x.t.Helper()
	count := func(concept string) int {
		n, err := x.db.NewSelect().Model((*memorynodes.MemoryNode)(nil)).Where("concept = ?", concept).
			Where("payload->>'artifactId' IN (?)", bun.In([]string{artifact, "v1:library:artifact:" + artifact})).
			Count(context.Background())
		if err != nil {
			x.t.Fatal(err)
		}
		return int(n)
	}
	return count("v1:library:share"), count("v1:library:shareNotice")
}

// noticesOf is how many of person's live notices name artifact.
func (x *boundaryShareFixture) noticesOf(person, artifact string) int {
	return len(noticesFor(x.rows(x.f.other, x.person(person), "librarySharedWithMe", nil), artifact))
}

// opens is the content route's answer to person for artifact, on the other replica.
func (x *boundaryShareFixture) opens(person, artifact string) (int, string) {
	code, body := x.download(x.f.other, x.person(person), artifact, "")
	return code, string(body)
}

// reaches is who sharer's share of artifact with group reached, by bare id.
func (x *boundaryShareFixture) reaches(sharer, artifact, group string) map[string]bool {
	x.t.Helper()
	var shares []map[string]any
	for _, share := range noticesFor(x.rows(x.f.other, x.person(sharer), "librarySharing", nil), artifact) {
		if memql.BareShortId(asString(share["recipientGroupId"])) == group {
			shares = append(shares, share)
		}
	}
	if len(shares) != 1 {
		x.t.Fatalf("%s's Sharing page lists %d shares of %s with %s, want 1: %v", sharer, len(shares), artifact, group, shares)
	}
	out := map[string]bool{}
	for _, member := range stringSliceField(shares[0], "memberUserIds") {
		out[memql.BareShortId(member)] = true
	}
	return out
}

func (x *boundaryShareFixture) set(people ...string) map[string]bool {
	out := map[string]bool{}
	for _, p := range people {
		out[x.ids[p]] = true
	}
	return out
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func TestADirectShareOfAClientsFileWithSomebodyOutsideIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	for _, outsider := range []string{"dev", "ada"} {
		_, err := x.share(x.f.first, x.person("m1"), x.brief, outsider, 7)
		want := x.name(outsider) + " has not been added to the client account this file belongs to. Its owner or one of its managers adds them first; then share the file again."
		if err == nil || err.Error() != want {
			t.Fatalf("m1 shared acme's brief with %s, whom acme never added: %v\n  want: %s", outsider, err, want)
		}
	}
	if shares, notices := x.written(x.brief); shares != 0 || notices != 0 {
		t.Fatalf("a refused share left %d share and %d notice rows", shares, notices)
	}
	if code, _ := x.opens("dev", x.brief); code != http.StatusNotFound {
		t.Fatalf("dev opened a file the share was refused for: %d", code)
	}

	// Once acme adds dev, the same call is a share.
	x.place(x.acme, "dev", auth.AccountMember, "active")
	x.mustShare(x.f.first, x.person("m1"), x.brief, "dev", 7)
	if n := x.noticesOf("dev", x.brief); n != 1 {
		t.Fatalf("dev, added to acme, has %d notices of the brief, want 1", n)
	}
	if code, body := x.opens("dev", x.brief); code != http.StatusOK || body != "the client's brief" {
		t.Fatalf("dev, added to acme, opening the brief shared with him: %d %q", code, body)
	}
}

func TestAGroupShareLeavesOutTheMemberWhoIsNotInTheAccount(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	if _, err := x.shareWithGroup(x.f.first, "m1", x.brief, x.team); err != nil {
		t.Fatalf("a group share with one member acme never added: %v", err)
	}
	if got := x.reaches("m1", x.brief, x.team); !sameSet(got, x.set("m2")) {
		t.Fatalf("the share with team reaches %v, want only m2: dev is not in acme", got)
	}
	if n := x.noticesOf("m2", x.brief); n != 1 {
		t.Fatalf("m2 has %d notices of the brief, want 1", n)
	}
	if code, body := x.opens("m2", x.brief); code != http.StatusOK || body != "the client's brief" {
		t.Fatalf("m2 opening the brief through the group: %d %q", code, body)
	}
	if n := x.noticesOf("dev", x.brief); n != 0 {
		t.Fatalf("dev, left out of the share, has %d notices of the brief", n)
	}
	// dev is answered exactly as for a file nobody shared.
	unshared := x.fileUnder("m1", "acme-unshared.txt", "never shared", x.acme)
	wantCode, wantBody := x.opens("dev", unshared)
	if code, body := x.opens("dev", x.brief); code != http.StatusNotFound || code != wantCode || body != wantBody {
		t.Fatalf("dev opening the brief: %d %q; a file nobody shared answers %d %q", code, body, wantCode, wantBody)
	}
}

// A member the account removes after a group share is left out of its
// renewal, which ends their notice as it ends the notice of a member who left
// the group.
func TestARenewedGroupShareEndsTheNoticeOfAMemberTheAccountRemoved(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	x.place(x.acme, "dev", auth.AccountMember, "active")
	first, err := x.shareWithGroup(x.f.first, "m1", x.brief, x.team)
	if err != nil {
		t.Fatal(err)
	}
	if got := x.reaches("m1", x.brief, x.team); !sameSet(got, x.set("m2", "dev")) || x.noticesOf("dev", x.brief) != 1 {
		t.Fatalf("while acme has dev, the share with team reaches %v and dev has %d notices", got, x.noticesOf("dev", x.brief))
	}
	x.place(x.acme, "dev", auth.AccountMember, "removed")
	renewed, err := x.shareWithGroup(x.f.second, "m1", x.brief, x.team)
	if err != nil {
		t.Fatal(err)
	}
	if renewed["shareId"] != first["shareId"] {
		t.Fatalf("sharing with team again made a second share: %v then %v", first, renewed)
	}
	if got := x.reaches("m1", x.brief, x.team); !sameSet(got, x.set("m2")) {
		t.Fatalf("the renewal reaches %v, want only m2", got)
	}
	if n := x.noticesOf("dev", x.brief); n != 0 {
		t.Fatalf("the renewal left dev, whom acme removed, %d notices of the brief", n)
	}
	if n := x.noticesOf("m2", x.brief); n != 1 {
		t.Fatalf("m2 has %d notices after the renewal, want 1", n)
	}
}

func TestAGroupShareWithNobodyInTheAccountIsRefusedWithNothingWritten(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	_, err := x.shareWithGroup(x.f.first, "m1", x.brief, x.staff)
	want := "nobody in that group has been added to the client account this file belongs to, so there is nobody to share it with"
	if err == nil || err.Error() != want {
		t.Fatalf("a group share whose members acme added none of: %v\n  want: %s", err, want)
	}
	if shares, notices := x.written(x.brief); shares != 0 || notices != 0 {
		t.Fatalf("a refused group share left %d share and %d notice rows", shares, notices)
	}
}

// failingReads is the engine, but its client boundary cannot answer for one
// person: what a read that failed looks like to libraryShareFile.
type failingReads struct {
	*memql.MemQLEngine
	person string
	err    error
}

func (f failingReads) PersonMayReadRow(ctx context.Context, userID, concept, id string, payload map[string]any) (bool, error) {
	if memql.BareShortId(userID) == f.person {
		return false, f.err
	}
	return f.MemQLEngine.PersonMayReadRow(ctx, userID, concept, id, payload)
}

func TestAFailedReadRefusesTheShareWithNothingWritten(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	gates, err := database.NewGatePool(dbtest.DSN(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gates.Close() })
	failure := errors.New("where m2 is placed could not be read")
	lib := NewIntegration(failingReads{MemQLEngine: x.f.engine, person: x.ids["m2"], err: failure}, func() *sql.DB { return gates })

	// A group share stops at the member nobody could answer for, though the
	// others might have been reached: half a share is no share.
	if _, err := x.shareWithGroup(lib, "m1", x.brief, x.team); !errors.Is(err, failure) {
		t.Fatalf("a group share with a member whose read failed: %v, want %v", err, failure)
	}
	// A direct share stops the same way.
	if _, err := x.share(lib, x.person("m1"), x.brief, "m2", 7); !errors.Is(err, failure) {
		t.Fatalf("a direct share with a person whose read failed: %v, want %v", err, failure)
	}
	if shares, notices := x.written(x.brief); shares != 0 || notices != 0 {
		t.Fatalf("a share refused by a failed read left %d share and %d notice rows", shares, notices)
	}
}

func TestASharedFileStopsOpeningWhenItsRecipientLeavesTheAccount(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	x.place(x.acme, "dev", auth.AccountMember, "active")
	x.mustShare(x.f.first, x.person("m1"), x.brief, "dev", 7)
	if code, _ := x.opens("dev", x.brief); code != http.StatusOK {
		t.Fatalf("dev, in acme, opening the brief shared with him: %d", code)
	}

	// acme takes dev out: the share still names him, but it no longer reaches him.
	x.place(x.acme, "dev", auth.AccountMember, "removed")
	if code, _ := x.opens("dev", x.brief); code != http.StatusNotFound {
		t.Fatalf("dev, removed from acme, still opened the brief: %d", code)
	}
	if _, err := x.f.second.handleSaveSharedCopy(x.person("dev"), map[string]any{"artifactId": x.brief}, 0); err == nil {
		t.Fatal("dev, removed from acme, saved a copy of the brief")
	}
	// His notice is his own row and stays listed until the share ends.
	if n := x.noticesOf("dev", x.brief); n != 1 {
		t.Fatalf("dev's notice of the brief after his removal: %d, want 1", n)
	}

	// Added again, he opens it again.
	x.place(x.acme, "dev", auth.AccountMember, "active")
	if code, body := x.opens("dev", x.brief); code != http.StatusOK || body != "the client's brief" {
		t.Fatalf("dev, added to acme again, opening the brief: %d %q", code, body)
	}
}

func TestAViewerOfTheAccountReceivesTheShare(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	// Recording on, on the replica the share is made on, so the share and its
	// notice are filed under the account the brief records, as on a live
	// cluster: the notice follows its share, which follows the brief.
	x.f.engine.SetAccountStampingEnabled(true)
	t.Cleanup(func() { x.f.engine.SetAccountStampingEnabled(false) })
	x.place(x.acme, "dev", auth.AccountViewer, "active")

	shareID := asString(x.mustShare(x.f.first, x.person("m1"), x.brief, "dev", 7)["shareId"])
	if n := x.noticesOf("dev", x.brief); n != 1 {
		t.Fatalf("dev, a Viewer of acme, has %d notices of the brief, want 1", n)
	}
	var notice memorynodes.MemoryNode
	if err := x.db.NewSelect().Model(&notice).Where("concept = ?", "v1:library:shareNotice").
		Where("id IN (?)", bun.In([]string{shareID, "v1:library:shareNotice:" + shareID})).
		OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(notice.Payload), x.acme) {
		t.Fatalf("dev's notice is not filed under acme, so it shows nothing about the mark: %s", notice.Payload)
	}
	if code, _ := x.opens("dev", x.brief); code != http.StatusOK {
		t.Fatalf("dev, a Viewer of acme, opening the brief: %d", code)
	}

	// The same notice written by hand in dev's name, without the mark: a new
	// row a Viewer files under acme, which the boundary refuses. That refusal,
	// half way through the share's notices, is what the mark is for.
	notice2 := map[string]any{
		"noticeId": shareID + "-by-hand", "shareId": shareID, "artifactId": x.brief, "sharerUserId": x.ids["m1"],
		"sharerDisplayName": x.name("m1"), "title": "acme-brief.txt", "expiresAt": asString(x.rows(x.f.engine, x.person("m1"), "libraryShareById", map[string]any{"shareId": shareID})[0]["expiresAt"]),
	}
	asDev := auth.ContextWithUserActor(x.person("m1"), x.ids["dev"])
	err := sharestore.Write(asDev, x.f.engine, "putLibraryShareNotice", notice2)
	if err == nil || !strings.Contains(err.Error(), memql.ErrClientAccountViewer.Error()) {
		t.Fatalf("a notice filed under acme in a Viewer's name with no mark: %v, want %v", err, memql.ErrClientAccountViewer)
	}
	if err := sharestore.Write(auth.ContextWithUnattendedAccount(asDev, x.acme), x.f.engine, "putLibraryShareNotice", notice2); err != nil {
		t.Fatalf("the same notice, marked for acme: %v", err)
	}
}

func TestAFileOfNoClientAccountIsSharedAsBefore(t *testing.T) {
	x := newBoundaryShareFixture(t)
	if x == nil {
		return
	}
	// A file of m1's that records no account.
	untied := x.fileUnder("m1", "untied.txt", "nobody's account", "")
	x.mustShare(x.f.first, x.person("m1"), untied, "dev", 7)
	if _, err := x.shareWithGroup(x.f.first, "m1", untied, x.team); err != nil {
		t.Fatal(err)
	}
	if got := x.reaches("m1", untied, x.team); !sameSet(got, x.set("m2", "dev")) {
		t.Fatalf("the share of a file with no account reaches %v, want m2 and dev", got)
	}
	// A file of ada's under the primary account.
	primary := x.fileUnder("ada", "primary.txt", "the primary account's", "self")
	x.mustShare(x.f.first, x.person("ada"), primary, "dev", 7)
	if _, err := x.shareWithGroup(x.f.first, "ada", primary, x.team); err != nil {
		t.Fatal(err)
	}
	if got := x.reaches("ada", primary, x.team); !sameSet(got, x.set("m1", "m2", "dev")) {
		t.Fatalf("the share of a primary-account file reaches %v, want m1, m2 and dev", got)
	}
	for _, c := range []struct{ person, artifact, body string }{
		{"dev", untied, "nobody's account"}, {"m2", untied, "nobody's account"},
		{"dev", primary, "the primary account's"}, {"m1", primary, "the primary account's"},
	} {
		if code, body := x.opens(c.person, c.artifact); code != http.StatusOK || body != c.body {
			t.Fatalf("%s opening a file shared with them: %d %q", c.person, code, body)
		}
	}

	// A share between two people the boundary judges neither of: m1, of acme,
	// shares acme's brief with o1, of beta.
	x.mustShare(x.f.first, x.person("m1"), x.brief, "o1", 7)
	if n := x.noticesOf("o1", x.brief); n != 1 {
		t.Fatalf("o1 has %d notices of the brief, want 1", n)
	}
	if code, _ := x.opens("o1", x.brief); code != http.StatusOK {
		t.Fatalf("o1 opening the brief shared with them: %d", code)
	}
}
