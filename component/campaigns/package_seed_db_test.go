package campaigns

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/compose/emaildoc"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// package_seed_db_test.go -- a package's emails seeded into its organization,
// and the newer version that waits on a template or the brand kit, against real
// engines: every rule of the seed, of Use and of Dismiss, on the DB lane. Two
// engines share one database, as two replicas do, each with its own worker
// registered as the integration, so the builtins run the whole way (the DSL
// declaration, the executor and the handler), the gates are the cross-replica
// locks, and templateForPackage reads the sync record inside the row as the
// real query does. The second replica's clock lags (newLayoutWorld).
//
// The files are read the way the deploy reads them, through
// emaildoc.ReadPackageEmail over a tree with pictures beside the JSON, so the
// documents and hashes the seed is given are a package's own.

// seedWorld is a layoutWorld with an organization a package deploys into.
type seedWorld struct {
	*layoutWorld
	account, pkg string
	// deploy is the deploy's actor as the stage calls the seed: the person who
	// confirmed it, with internal origin.
	deploy context.Context
}

func newSeedWorld(t *testing.T) *seedWorld {
	t.Helper()
	w := newLayoutWorld(t)
	s := &seedWorld{layoutWorld: w, account: w.suffix + "-org", pkg: "acme-site"}
	w.createOrganization(t, s.account, "Package client")
	s.deploy = auth.ContextWithInternalOrigin(w.owner)
	return s
}

// The package's files.
const (
	welcomePath = "templates/welcome.email.json"
	thanksPath  = "templates/thanks.email.json"
	reorderPath = "templates/reorder.email.json"
)

// emailVersion is a version of one of the package's emails: the built-in
// Confirmation with nothing left to fix, so it can be published, its hero a
// picture file beside the JSON, and a subject of its own, which is its
// headline too, so the HTML of each version is its own.
func emailVersion(t *testing.T, subject string) map[string]any {
	t.Helper()
	doc := readyConfirmation(t)
	doc["subject"] = subject
	setBlock(t, doc, "headline", func(b map[string]any) { b["text"] = subject })
	setBlock(t, doc, "hero", func(b map[string]any) { b["src"] = "file:templates/welcome/hero.png" })
	return doc
}

// personsEmail is an email as a person saves it in the editor: its pictures
// embedded, and a subject and headline of its own.
func personsEmail(t *testing.T, subject string) map[string]any {
	t.Helper()
	doc := readyConfirmation(t)
	doc["subject"] = subject
	setBlock(t, doc, "headline", func(b map[string]any) { b["text"] = subject })
	return doc
}

// packageFiles is an email/ tree: the template files by path, each written as
// the repository holds it (the document plus its "name"), the picture they
// name, and brand.json when kit is not nil (its logo a picture file too).
func packageFiles(t *testing.T, kit map[string]any, templates map[string]packageTemplateFile) fstest.MapFS {
	t.Helper()
	tree := fstest.MapFS{
		"templates/welcome/hero.png": &fstest.MapFile{Data: previewPNG(t, 6, 4)},
		"brand/logo.png":             &fstest.MapFile{Data: previewPNG(t, 4, 3)},
	}
	for path, file := range templates {
		body := maps.Clone(file.doc)
		body["name"] = file.name
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		tree[path] = &fstest.MapFile{Data: data}
	}
	if kit != nil {
		withFile := maps.Clone(kit)
		logo := maps.Clone(part(kit, "logo"))
		logo["src"] = "file:brand/logo.png"
		withFile["logo"] = logo
		data, err := json.Marshal(withFile)
		if err != nil {
			t.Fatal(err)
		}
		tree["brand.json"] = &fstest.MapFile{Data: data}
	}
	return tree
}

type packageTemplateFile struct {
	name string
	doc  map[string]any
}

// withFilePurpose is doc as a file that names its purpose: packageFiles writes
// the doc's top-level keys beside "name", so the purpose is the file's.
func withFilePurpose(doc map[string]any, purpose string) map[string]any {
	out := maps.Clone(doc)
	out["purpose"] = purpose
	return out
}

// seedCall is a deploy's call of the seed: the arguments it sends, made from
// the files exactly as the stage makes them, and the hash of each file.
type seedCall struct {
	args   map[string]any
	hashes map[string]string
}

// read reads the tree as the deploy does and makes the seed's arguments.
func (s *seedWorld) read(t *testing.T, tree fstest.MapFS) seedCall {
	t.Helper()
	templates, kit, problems, err := emaildoc.ReadPackageEmail(tree)
	if err != nil || len(problems) > 0 {
		t.Fatalf("the package does not read: %v %+v", err, problems)
	}
	c := seedCall{hashes: map[string]string{}}
	files := []any{}
	for _, tpl := range templates {
		doc, err := documentObject(tpl.Document)
		if err != nil {
			t.Fatal(err)
		}
		file := map[string]any{"path": tpl.Path, "name": tpl.Name, "document": doc, "contentHash": tpl.Hash}
		if tpl.Purpose != "" {
			file["purpose"] = tpl.Purpose // as the stage sends it: only a file that names one
		}
		files = append(files, file)
		c.hashes[tpl.Path] = tpl.Hash
	}
	c.args = map[string]any{"accountId": s.account, "package": s.pkg, "templates": files}
	if kit != nil {
		var object map[string]any
		if err := json.Unmarshal(kit.JSON, &object); err != nil {
			t.Fatal(err)
		}
		c.args["brandKit"] = map[string]any{"kit": object, "contentHash": kit.Hash}
		c.hashes["brand.json"] = kit.Hash
	}
	return c
}

// pkgFile reads one version of one email as a package of that file alone.
func (s *seedWorld) pkgFile(t *testing.T, path, name, subject string) seedCall {
	t.Helper()
	return s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{path: {name, emailVersion(t, subject)}}))
}

type seedLine struct{ Path, Outcome, Message string }

// seedOn runs campaignSeedPackageEmail through replica r's engine as the deploy
// runs it, and answers its lines in order.
func (s *seedWorld) seedOn(t *testing.T, r int, ctx context.Context, c seedCall) ([]seedLine, error) {
	t.Helper()
	rendered, err := langparser.RenderCall("campaignSeedPackageEmail", c.args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.engines[r].Execute(ctx, "builtin "+rendered)
	if err != nil {
		return nil, err
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		t.Fatalf("the seed answered %d rows: %v", len(rows), rows)
	}
	list, ok := rows[0]["results"].([]any)
	if !ok {
		t.Fatalf("the seed's answer has no results: %v", rows[0])
	}
	lines := make([]seedLine, 0, len(list))
	for _, item := range list {
		line, _ := item.(map[string]any)
		lines = append(lines, seedLine{str(line, "path"), str(line, "outcome"), str(line, "message")})
	}
	return lines, nil
}

func (s *seedWorld) seed(t *testing.T, r int, c seedCall) []seedLine {
	t.Helper()
	lines, err := s.seedOn(t, r, s.deploy, c)
	if err != nil {
		t.Fatalf("the seed on replica %d: %v", r, err)
	}
	return lines
}

// outcomes is the lines as "path outcome", in their order.
func outcomes(lines []seedLine) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, l.Path+" "+l.Outcome)
	}
	return out
}

func wantOutcomes(t *testing.T, lines []seedLine, want ...string) {
	t.Helper()
	if got := outcomes(lines); !reflect.DeepEqual(got, want) {
		t.Fatalf("the seed reported %v, want %v (lines %+v)", got, want, lines)
	}
}

// idFor is the id the seed gives a file's template, the formula spelled out
// here and not taken from the handler: sha256 of the organization, the package
// and the path, the first 32 hex characters.
func (s *seedWorld) idFor(path string) string {
	sum := sha256.Sum256([]byte("memql/campaigns/template-package\x00" + s.account + "\x00" + s.pkg + "\x00" + path))
	return hex.EncodeToString(sum[:])[:32]
}

// template is a template as it is stored now.
func (s *seedWorld) template(t *testing.T, id string) map[string]any {
	t.Helper()
	rows, err := s.workers[1].store.rows(memql.ContextWithFreshRead(s.owner), call("query", "templateById", arg{"templateId", id}))
	if err != nil || len(rows) != 1 {
		t.Fatalf("templateById(%s): %v %v", id, rows, err)
	}
	return rows[0]
}

// exists says whether a template is stored under id.
func (s *seedWorld) exists(t *testing.T, id string) bool {
	t.Helper()
	rows, err := s.workers[1].store.rows(memql.ContextWithFreshRead(s.owner), call("query", "templateById", arg{"templateId", id}))
	if err != nil {
		t.Fatal(err)
	}
	return len(rows) > 0
}

// versions is how many versions the database holds of a row.
func (s *seedWorld) versions(t *testing.T, concept, id string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND id = ?`, concept, concept+":"+id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// packageTemplates is how many templates of the organization carry a sync
// record of the package.
func (s *seedWorld) packageTemplates(t *testing.T) int {
	t.Helper()
	var n int
	err := s.db.QueryRowContext(context.Background(),
		`SELECT count(DISTINCT id) FROM "MemoryNodes" WHERE concept = 'v1:campaigns:template' AND payload->>'accountId' IN (?, ?) AND payload->'packageSource'->>'package' = ?`,
		s.account, "v1:accounts:account:"+s.account, s.pkg).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// save is a person's save, publish, archive or restore of a template on replica
// r, holding revision. It answers the new revision.
func (s *seedWorld) save(t *testing.T, r int, id, revision, action, name string, doc map[string]any) string {
	t.Helper()
	nodes, err := s.trySave(r, id, revision, action, name, doc)
	if err != nil {
		t.Fatalf("%s on replica %d: %v", action, r, err)
	}
	return decodeSaved(t, nodes).Revision
}

func (s *seedWorld) trySave(r int, id, revision, action, name string, doc map[string]any) ([]memorynodes.MemoryNode, error) {
	args := map[string]any{"templateId": id, "accountId": s.account, "name": name, "expectedRevision": revision, "action": action}
	if doc != nil {
		args["content"] = doc
	}
	return s.workers[r].handleSaveTemplate(s.owner, args, 0)
}

// act runs campaignUsePackageVersion or campaignDismissPackageVersion through
// replica r's engine as a person does, and answers the revision.
func (s *seedWorld) act(t *testing.T, r int, builtin string, args map[string]any) (string, error) {
	t.Helper()
	rendered, err := langparser.RenderCall(builtin, args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.engines[r].Execute(s.owner, "builtin "+rendered)
	if err != nil {
		return "", err
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 || str(rows[0], "revision") == "" {
		t.Fatalf("%s answered %v", builtin, rows)
	}
	return str(rows[0], "revision"), nil
}

func revisionOf(row map[string]any) string {
	return templateTime(row["createdAt"]).UTC().Format(time.RFC3339Nano)
}

// syncRecord is a row's packageSource, read as the clients read it.
func syncRecord(row map[string]any) map[string]string {
	object, _ := row["packageSource"].(map[string]any)
	if object == nil {
		return nil
	}
	return map[string]string{
		"package": str(object, "package"), "path": str(object, "path"),
		"contentHash": str(object, "contentHash"), "syncedRevision": str(object, "syncedRevision"),
	}
}

// wantSync fails unless the row's sync record is the package's file at hash,
// synced at the revision given.
func (s *seedWorld) wantSync(t *testing.T, row map[string]any, path, hash, synced string) {
	t.Helper()
	got := syncRecord(row)
	if got == nil || got["package"] != s.pkg || got["path"] != path || got["contentHash"] != hash ||
		!templateTime(got["syncedRevision"]).Equal(templateTime(synced)) || templateTime(synced).IsZero() {
		t.Fatalf("packageSource = %v, want {%s %s %s synced at %s}", got, s.pkg, path, hash, synced)
	}
}

// waiting is the hash of the version waiting on a row, or "" when nothing
// waits. The one rule a client applies: a version waits when pendingVersion has
// a contentHash (a cleared one is {}, because the concept refuses null).
func waiting(row map[string]any) string {
	object, _ := row["pendingVersion"].(map[string]any)
	return str(object, "contentHash")
}

// TestSeedCreatesADraft: a file the organization has no template for arrives
// as a draft, under the id made from the organization, the package and the
// path, rendered exactly as a person's save of the same email is, with the sync
// record of the file. Nothing waits on it.
func TestSeedCreatesADraft(t *testing.T) {
	s := newSeedWorld(t)
	c := s.pkgFile(t, welcomePath, "Welcome", "Welcome to Acme")
	wantOutcomes(t, s.seed(t, 0, c), welcomePath+" created")

	id := s.idFor(welcomePath)
	row := s.template(t, id)
	if str(row, "status") != "draft" || str(row, "name") != "Welcome" || str(row, "subject") != "Welcome to Acme" {
		t.Fatalf("the seeded template: %v", row)
	}
	s.wantSync(t, row, welcomePath, c.hashes[welcomePath], revisionOf(row))
	if waiting(row) != "" {
		t.Fatalf("a version waits on a new template: %v", row["pendingVersion"])
	}
	if bare(str(row, "ownerUserId")) != s.ownerID {
		t.Errorf("the template is owned by %s, not the deploy's actor %s", str(row, "ownerUserId"), s.ownerID)
	}
	sent := c.args["templates"].([]any)[0].(map[string]any)["document"].(map[string]any)
	if stored, _ := row["document"].(map[string]any); !sameJSON(t, stored, sent) || !strings.Contains(str(row, "htmlBody"), "data:image/png;base64,") {
		t.Fatalf("the stored document is not the file's, with its picture inlined: %v", stored)
	}

	// The same email saved by a person into another template stores the same
	// rendering: what sends is made the way every save makes it.
	person := s.suffix + "-by-hand"
	s.save(t, 1, person, "", "save", "Welcome", sent)
	byHand := s.template(t, person)
	for _, field := range []string{"subject", "textBody", "htmlBody", "preheader", "layoutId"} {
		if str(row, field) != str(byHand, field) || str(row, field) == "" && field != "preheader" {
			t.Errorf("%s: the seed stored %.80q, a person's save %.80q", field, str(row, field), str(byHand, field))
		}
	}

	// The template is found again by the file, on the other replica.
	ref, found, err := s.workers[1].store.TemplateForPackage(memql.ContextWithFreshRead(s.owner), s.account, s.pkg, welcomePath)
	if err != nil || !found || bare(str(ref, "id")) != id {
		t.Fatalf("templateForPackage = %v %v %v, want %s", ref, found, err, id)
	}
	if n := s.versions(t, "v1:campaigns:template", id); n != 1 {
		t.Errorf("the create wrote %d versions, want 1", n)
	}
}

// TestSeedLeavesAnUnchangedFile: a file whose hash is the one last synced, or
// the one already waiting, is left alone: no write, whichever replica runs it.
func TestSeedLeavesAnUnchangedFile(t *testing.T) {
	s := newSeedWorld(t)
	v1, v2 := s.pkgFile(t, welcomePath, "Welcome", "Version one"), s.pkgFile(t, welcomePath, "Welcome", "Version two")
	id := s.idFor(welcomePath)
	s.seed(t, 0, v1)
	created := revisionOf(s.template(t, id))
	wantOutcomes(t, s.seed(t, 1, v1), welcomePath+" unchanged")
	if got := revisionOf(s.template(t, id)); got != created {
		t.Fatalf("an unchanged file wrote the template: %s then %s", created, got)
	}

	// A person edits, so version two waits; seeding version two again, or
	// version one, changes nothing.
	s.save(t, 0, id, created, "save", "Welcome", personsEmail(t, "Edited by a person"))
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" waiting")
	row := s.template(t, id)
	before := revisionOf(row)
	for _, c := range []seedCall{v2, v1} {
		wantOutcomes(t, s.seed(t, 1, c), welcomePath+" unchanged")
	}
	if after := s.template(t, id); revisionOf(after) != before || waiting(after) != v2.hashes[welcomePath] {
		t.Fatalf("re-seeding wrote the template: %s then %s, waiting %s", before, revisionOf(after), waiting(after))
	}
}

// TestSeedUpdatesAnUntouchedDraft: a draft nobody changed since the last sync
// (its revision is the one the sync recorded) is updated in place, still a
// draft, rendered again, and the new sync is recorded.
func TestSeedUpdatesAnUntouchedDraft(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	first := s.template(t, id)

	v2 := s.pkgFile(t, welcomePath, "Welcome back", "Version two")
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" updated")
	row := s.template(t, id)
	if str(row, "status") != "draft" || str(row, "name") != "Welcome back" || str(row, "subject") != "Version two" ||
		!strings.Contains(str(row, "htmlBody"), "Version two") || str(row, "htmlBody") == str(first, "htmlBody") {
		t.Fatalf("the updated template: %v", row)
	}
	if !templateTime(row["createdAt"]).After(templateTime(first["createdAt"])) {
		t.Fatalf("the update was stamped %v, not after %v", row["createdAt"], first["createdAt"])
	}
	s.wantSync(t, row, welcomePath, v2.hashes[welcomePath], revisionOf(row))

	// Again, on the replica whose clock lags: still untouched, still updated,
	// and stamped after what it read.
	v3 := s.pkgFile(t, welcomePath, "Welcome back", "Version three")
	wantOutcomes(t, s.seed(t, 1, v3), welcomePath+" updated")
	third := s.template(t, id)
	if str(third, "subject") != "Version three" || !templateTime(third["createdAt"]).After(templateTime(row["createdAt"])) {
		t.Fatalf("the second update: %v", third)
	}
	s.wantSync(t, third, welcomePath, v3.hashes[welcomePath], revisionOf(third))
}

// TestSeedMakesAnEditedDraftWait: a draft a person saved since the sync keeps
// what the person wrote. The file's version waits on it, with its name,
// document and hash, and a newer file replaces what waits. The sync record
// stays the one the person's edit started from.
func TestSeedMakesAnEditedDraftWait(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	v1 := s.pkgFile(t, welcomePath, "Welcome", "Version one")
	s.seed(t, 0, v1)
	synced := revisionOf(s.template(t, id))
	edited := s.save(t, 1, id, synced, "save", "Welcome, as edited", personsEmail(t, "Edited by a person"))

	v2 := s.pkgFile(t, welcomePath, "Welcome", "Version two")
	lines := s.seed(t, 0, v2)
	wantOutcomes(t, lines, welcomePath+" waiting")
	row := s.template(t, id)
	if str(row, "subject") != "Edited by a person" || str(row, "name") != "Welcome, as edited" || str(row, "status") != "draft" {
		t.Fatalf("the seed changed the person's draft: %v", row)
	}
	if revisionOf(row) == edited {
		t.Fatal("the waiting version was not written")
	}
	pending, _ := row["pendingVersion"].(map[string]any)
	sent := v2.args["templates"].([]any)[0].(map[string]any)["document"]
	if waiting(row) != v2.hashes[welcomePath] || str(pending, "name") != "Welcome" || !sameJSON(t, pending["document"], sent) ||
		templateTime(str(pending, "at")).IsZero() {
		t.Fatalf("pendingVersion = %v", pending)
	}
	s.wantSync(t, row, welcomePath, v1.hashes[welcomePath], synced)

	// A newer file replaces what waits; the person's draft still stands.
	v3 := s.pkgFile(t, welcomePath, "Welcome", "Version three")
	wantOutcomes(t, s.seed(t, 1, v3), welcomePath+" waiting")
	row = s.template(t, id)
	if str(row, "subject") != "Edited by a person" || waiting(row) != v3.hashes[welcomePath] {
		t.Fatalf("after a newer file: subject %q, waiting %s", str(row, "subject"), waiting(row))
	}
	s.wantSync(t, row, welcomePath, v1.hashes[welcomePath], synced)
}

// TestSeedMakesAReadyTemplateWaitAndItKeepsSending: a template that is ready
// keeps its document and the HTML a send uses, and stays ready, until a person
// uses the version that waits.
func TestSeedMakesAReadyTemplateWaitAndItKeepsSending(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	v1 := s.pkgFile(t, welcomePath, "Welcome", "Version one")
	s.seed(t, 0, v1)
	row := s.template(t, id)
	published := s.save(t, 1, id, revisionOf(row), "publish", "Welcome", row["document"].(map[string]any))
	sending, found, err := s.workers[0].store.TemplateByID(memql.ContextWithFreshRead(s.owner), id)
	if err != nil || !found || sending.Status != "ready" || sending.HTMLBody == "" {
		t.Fatalf("the published template: %+v %v %v", sending, found, err)
	}
	document := row["document"]

	v2 := s.pkgFile(t, welcomePath, "Welcome", "Version two")
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" waiting")
	after, _, err := s.workers[1].store.TemplateByID(memql.ContextWithFreshRead(s.owner), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != "ready" || after.HTMLBody != sending.HTMLBody || after.Subject != sending.Subject || after.TextBody != sending.TextBody {
		t.Fatalf("a send now reads %+v, not what was published", after)
	}
	row = s.template(t, id)
	if !sameJSON(t, row["document"], document) || waiting(row) != v2.hashes[welcomePath] || revisionOf(row) == published {
		t.Fatalf("the ready template after the seed: %v", row)
	}

	// Until Use it: then the template sends the new version, and stays ready.
	if _, err := s.act(t, 0, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(row)}); err != nil {
		t.Fatal(err)
	}
	used, _, err := s.workers[1].store.TemplateByID(memql.ContextWithFreshRead(s.owner), id)
	if err != nil || used.Status != "ready" || used.Subject != "Version two" || used.HTMLBody == sending.HTMLBody || !strings.Contains(used.HTMLBody, "Version two") {
		t.Fatalf("after Use it a send reads %+v (%v)", used, err)
	}
}

// TestSeedSkipsArchivedAndWriting: an archived template, and one MemQL is
// writing, are left as they are when their file changes, and said so. An
// unchanged file is "unchanged" whatever the template's state: the rules are
// taken in their order.
func TestSeedSkipsArchivedAndWriting(t *testing.T) {
	s := newSeedWorld(t)
	welcome, thanks := s.idFor(welcomePath), s.idFor(thanksPath)
	v1 := s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{
		welcomePath: {"Welcome", emailVersion(t, "Welcome one")}, thanksPath: {"Thanks", emailVersion(t, "Thanks one")},
	}))
	wantOutcomes(t, s.seed(t, 0, v1), thanksPath+" created", welcomePath+" created")

	s.save(t, 0, welcome, revisionOf(s.template(t, welcome)), "archive", "", nil)
	row := s.template(t, thanks)
	c := composition{
		GoalID: "v1:work:goal:" + s.suffix, State: compositionWriting, StartedAt: time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC),
		BaseRevision: templateTime(row["createdAt"]), Request: compositionRequest{LayoutID: "builtin:confirmation", Name: "Thanks", RequestedBy: s.ownerID},
	}
	if _, err := s.workers[0].writeComposition(s.owner, s.account, thanks, c); err != nil {
		t.Fatal(err)
	}
	archived, writing := s.template(t, welcome), s.template(t, thanks)

	v2 := s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{
		welcomePath: {"Welcome", emailVersion(t, "Welcome two")}, thanksPath: {"Thanks", emailVersion(t, "Thanks two")},
	}))
	lines := s.seed(t, 1, v2)
	wantOutcomes(t, lines, thanksPath+" writing", welcomePath+" archived")
	if lines[0].Message != "skipped: MemQL is writing it" {
		t.Errorf("the writing line says %q", lines[0].Message)
	}
	for id, before := range map[string]map[string]any{welcome: archived, thanks: writing} {
		after := s.template(t, id)
		if revisionOf(after) != revisionOf(before) || waiting(after) != "" {
			t.Errorf("template %s was written: %s then %s, waiting %q", id, revisionOf(before), revisionOf(after), waiting(after))
		}
	}
	if stored, _ := compositionFromRow(s.template(t, thanks)); stored.State != compositionWriting || !stored.BaseRevision.Equal(templateTime(writing["createdAt"])) {
		t.Errorf("the composition is no longer in step: %+v", stored)
	}

	// The files the templates were synced from are unchanged, archived or not.
	wantOutcomes(t, s.seed(t, 0, v1), thanksPath+" unchanged", welcomePath+" unchanged")
}

// TestSeedConflictBecomesWaiting: a person's save that lands between the
// seed's read of an untouched draft and its write is never overwritten. The
// seed's write is checked against the revision it read, and the conflict
// becomes a waiting version, not a retry.
func TestSeedConflictBecomesWaiting(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	v1 := s.pkgFile(t, welcomePath, "Welcome", "Version one")
	s.seed(t, 0, v1)
	synced := revisionOf(s.template(t, id))

	// The seed runs on replica 0. Just before it takes the template's lock (it
	// has read the row, found an untouched draft and rendered the new version),
	// a person's save lands on replica 1, through that replica's own gate.
	gate := s.workers[0].templateGate
	landed := false
	s.workers[0].templateGate = func(ctx context.Context, key string) (func(), error) {
		if key == id && !landed {
			landed = true
			s.save(t, 1, id, synced, "save", "Welcome", personsEmail(t, "Saved during the seed"))
		}
		return gate(ctx, key)
	}
	v2 := s.pkgFile(t, welcomePath, "Welcome", "Version two")
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" waiting")
	if !landed {
		t.Fatal("the person's save never landed")
	}
	row := s.template(t, id)
	if str(row, "subject") != "Saved during the seed" || waiting(row) != v2.hashes[welcomePath] {
		t.Fatalf("after the conflict: subject %q, waiting %s", str(row, "subject"), waiting(row))
	}
	s.wantSync(t, row, welcomePath, v1.hashes[welcomePath], synced)
	// Three versions: the seed's create, the person's save, the waiting version.
	if n := s.versions(t, "v1:campaigns:template", id); n != 3 {
		t.Errorf("%d versions, want 3", n)
	}

	// The write is checked against the revision the seed read, whoever made
	// the write in between, the package sync included. Use it makes the draft
	// untouched again; then a second deploy updates it in place between this
	// seed's read and its write. The draft is still untouched when this seed
	// takes the lock, and it is still not written over: its version waits.
	s.workers[0].templateGate = gate
	if _, err := s.act(t, 1, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(row)}); err != nil {
		t.Fatal(err)
	}
	v3, v4 := s.pkgFile(t, welcomePath, "Welcome", "Version three"), s.pkgFile(t, welcomePath, "Welcome", "Version four")
	landed = false
	s.workers[0].templateGate = func(ctx context.Context, key string) (func(), error) {
		if key == id && !landed {
			landed = true
			wantOutcomes(t, s.seed(t, 1, v3), welcomePath+" updated")
		}
		return gate(ctx, key)
	}
	wantOutcomes(t, s.seed(t, 0, v4), welcomePath+" waiting")
	s.workers[0].templateGate = gate
	row = s.template(t, id)
	if !landed || str(row, "subject") != "Version three" || waiting(row) != v4.hashes[welcomePath] {
		t.Fatalf("after a second deploy's write in between: subject %q, waiting %s", str(row, "subject"), waiting(row))
	}
}

// TestUseMakesTheWaitingVersionCurrent: Use it replaces the document and the
// name with the waiting version's, rendered as a person's save renders it, with
// the status as it was, on the revision the person read. The sync record is
// the version used, at the new revision, and nothing waits after.
func TestUseMakesTheWaitingVersionCurrent(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	edited := s.save(t, 1, id, revisionOf(s.template(t, id)), "save", "Welcome", personsEmail(t, "Edited by a person"))
	v2 := s.pkgFile(t, welcomePath, "Welcome back", "Version two")
	s.seed(t, 0, v2)
	row := s.template(t, id)

	use := func(revision string) (string, error) {
		return s.act(t, 1, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revision})
	}
	if _, err := use(edited); err == nil || !strings.Contains(err.Error(), errTemplateChanged.Error()) {
		t.Fatalf("Use on a revision the person did not read: %v", err)
	}
	revision, err := use(revisionOf(row))
	if err != nil {
		t.Fatal(err)
	}
	used := s.template(t, id)
	if revisionOf(used) != revision || str(used, "status") != "draft" || str(used, "name") != "Welcome back" || str(used, "subject") != "Version two" {
		t.Fatalf("after Use it: %v", used)
	}
	if !sameJSON(t, used["document"], row["pendingVersion"].(map[string]any)["document"]) || waiting(used) != "" {
		t.Fatalf("after Use it the document is %v and %q waits", used["document"], waiting(used))
	}
	s.wantSync(t, used, welcomePath, v2.hashes[welcomePath], revision)
	person := s.suffix + "-by-hand"
	s.save(t, 0, person, "", "save", "Welcome back", used["document"].(map[string]any))
	if byHand := s.template(t, person); str(used, "htmlBody") != str(byHand, "htmlBody") || str(used, "textBody") != str(byHand, "textBody") {
		t.Error("Use it did not render the version as a person's save does")
	}

	if _, err := use(revision); err == nil || !strings.Contains(err.Error(), "nothing from the package is waiting") {
		t.Fatalf("Use with nothing waiting: %v", err)
	}
	// The version used is the one synced: the same file is unchanged, and the
	// draft is untouched again, so the next file updates it in place.
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" unchanged")
	wantOutcomes(t, s.seed(t, 1, s.pkgFile(t, welcomePath, "Welcome back", "Version three")), welcomePath+" updated")

	// A ready template takes a waiting version only when it can still be sent:
	// one with something left to fix is refused, as publishing it would be.
	row = s.template(t, id)
	s.save(t, 0, id, revisionOf(row), "publish", "Welcome back", row["document"].(map[string]any))
	unfinished := emailVersion(t, "Version four")
	footerLink(t, unfinished, "Contact us", "")
	broken := s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{welcomePath: {"Welcome back", unfinished}}))
	wantOutcomes(t, s.seed(t, 0, broken), welcomePath+" waiting")
	row = s.template(t, id)
	if _, err := use(revisionOf(row)); err == nil || !strings.Contains(err.Error(), "fix these before publishing") {
		t.Fatalf("Use of a version that cannot be sent, on a ready template: %v", err)
	}
	if after := s.template(t, id); revisionOf(after) != revisionOf(row) || str(after, "status") != "ready" || waiting(after) != broken.hashes[welcomePath] {
		t.Fatalf("a refused Use wrote the template: %v", after)
	}
}

// classify is a person's change of a template's purpose on replica r, holding
// revision. It answers the new revision.
func (s *seedWorld) classify(t *testing.T, r int, id, revision, purpose string) string {
	t.Helper()
	nodes, err := s.workers[r].handleSaveTemplate(s.owner, map[string]any{
		"templateId": id, "accountId": s.account, "expectedRevision": revision, "action": "classify", "purpose": purpose,
	}, 0)
	if err != nil {
		t.Fatalf("classify on replica %d: %v", r, err)
	}
	return decodeSaved(t, nodes).Revision
}

// TestUseOnAReadyTemplateIsJudgedAsPublishingIt: Use it on a ready template
// puts the waiting version live, so it is refused exactly where publishing that
// version would be (template.go, publishCheck): judged by the template's own
// purpose, and with no merge tag a send cannot fill in. A transactional
// template takes a version with no unsubscribe link and refuses one with it; a
// marketing template refuses a version with a mistyped tag. A refused Use
// writes nothing, and the version still waits.
func TestUseOnAReadyTemplateIsJudgedAsPublishingIt(t *testing.T) {
	s := newSeedWorld(t)
	use := func(r int, id string) (string, error) {
		return s.act(t, r, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(s.template(t, id))})
	}
	refused := func(id string, before map[string]any, hash string) {
		t.Helper()
		if after := s.template(t, id); revisionOf(after) != revisionOf(before) || str(after, "status") != "ready" || waiting(after) != hash {
			t.Fatalf("a refused Use wrote the template: %v", after)
		}
	}

	// A message about one person's own request: no unsubscribe link, ready.
	id := s.idFor(welcomePath)
	transactional := func(subject string) seedCall {
		return s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{welcomePath: {"Welcome", withoutEngineLinks(t, emailVersion(t, subject))}}))
	}
	s.seed(t, 0, transactional("Version one"))
	row := s.template(t, id)
	classified := s.classify(t, 1, id, revisionOf(row), purposeTransactional)
	s.save(t, 0, id, classified, "publish", "Welcome", row["document"].(map[string]any))

	v2 := transactional("Version two")
	wantOutcomes(t, s.seed(t, 0, v2), welcomePath+" waiting")
	revision, err := use(1, id)
	if err != nil {
		t.Fatalf("Use of a version the transactional template can send: %v", err)
	}
	used := s.template(t, id)
	if revisionOf(used) != revision || str(used, "status") != "ready" || str(used, "purpose") != purposeTransactional || str(used, "subject") != "Version two" || waiting(used) != "" {
		t.Fatalf("after Use it: %v", used)
	}
	linked := s.pkgFile(t, welcomePath, "Welcome", "Version three")
	wantOutcomes(t, s.seed(t, 0, linked), welcomePath+" waiting")
	row = s.template(t, id)
	if _, err := use(0, id); err == nil || !strings.Contains(err.Error(), transactionalLinkSentence) {
		t.Fatalf("Use of a version with the unsubscribe link, on a ready transactional template: %v", err)
	}
	refused(id, row, linked.hashes[welcomePath])

	// A marketing template, ready, and a version with a tag no send fills in.
	other := s.idFor(thanksPath)
	s.seed(t, 0, s.pkgFile(t, thanksPath, "Thanks", "Thanks one"))
	row = s.template(t, other)
	s.save(t, 1, other, revisionOf(row), "publish", "Thanks", row["document"].(map[string]any))
	mistyped := s.pkgFile(t, thanksPath, "Thanks", "Thanks {{firstName}}")
	wantOutcomes(t, s.seed(t, 0, mistyped), thanksPath+" waiting")
	row = s.template(t, other)
	if _, err := use(1, other); err == nil || !strings.Contains(err.Error(), "{{firstName}} is not a tag this email can fill in.") {
		t.Fatalf("Use of a version with an unknown merge tag, on a ready template: %v", err)
	}
	refused(other, row, mistyped.hashes[thanksPath])
}

// TestAFilesPurposeIsAppliedWhereItsContentIs: a template file may name its
// purpose (owner's decision 2026-11-28), and it goes where the file's content
// goes: onto the template the file creates and onto a draft nobody edited since
// the sync. Anywhere else the version waits with its purpose, the template
// keeps its own, and Use it applies both. A file that names none leaves the
// template's purpose as it is, as before a file could name one, and a change
// of purpose alone is a change of the file.
func TestAFilesPurposeIsAppliedWhereItsContentIs(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	version := func(subject, purpose string) seedCall {
		doc := withoutEngineLinks(t, emailVersion(t, subject))
		if purpose != "" {
			doc = withFilePurpose(doc, purpose)
		}
		return s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{welcomePath: {"Welcome", doc}}))
	}
	purposeIs := func(want, subject string) map[string]any {
		t.Helper()
		row := s.template(t, id)
		if str(row, "purpose") != want || str(row, "subject") != subject {
			t.Fatalf("the template is purpose %q, subject %q; want %q, %q", str(row, "purpose"), str(row, "subject"), want, subject)
		}
		return row
	}

	wantOutcomes(t, s.seed(t, 0, version("Version one", purposeTransactional)), welcomePath+" created")
	purposeIs(purposeTransactional, "Version one")

	// The same email, another purpose: a change, which an untouched draft takes.
	again := version("Version one", purposeMarketing)
	if again.hashes[welcomePath] == version("Version one", purposeTransactional).hashes[welcomePath] {
		t.Fatal("a change of purpose alone did not change the file's hash")
	}
	wantOutcomes(t, s.seed(t, 1, again), welcomePath+" updated")
	purposeIs(purposeMarketing, "Version one")

	// A file that names none: the content is updated, the purpose stays.
	wantOutcomes(t, s.seed(t, 0, version("Version two", "")), welcomePath+" updated")
	row := purposeIs(purposeMarketing, "Version two")

	// Edited since the sync: the version waits with its purpose, and the
	// template keeps its own until Use it.
	s.save(t, 1, id, revisionOf(row), "save", "Welcome", withoutEngineLinks(t, personsEmail(t, "Mine")))
	v3 := version("Version three", purposeTransactional)
	wantOutcomes(t, s.seed(t, 0, v3), welcomePath+" waiting")
	row = purposeIs(purposeMarketing, "Mine")
	pending, _ := row["pendingVersion"].(map[string]any)
	if waiting(row) != v3.hashes[welcomePath] || str(pending, "purpose") != purposeTransactional {
		t.Fatalf("what waits: %v", pending)
	}
	if _, err := s.act(t, 1, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(row)}); err != nil {
		t.Fatalf("Use it: %v", err)
	}
	if row = purposeIs(purposeTransactional, "Version three"); waiting(row) != "" || str(row, "status") != "draft" {
		t.Fatalf("after Use it: status %q, waiting %q", str(row, "status"), waiting(row))
	}

	// A version that names no purpose, used, leaves the purpose as it is.
	s.save(t, 0, id, revisionOf(row), "save", "Welcome", withoutEngineLinks(t, personsEmail(t, "Mine again")))
	wantOutcomes(t, s.seed(t, 1, version("Version four", "")), welcomePath+" waiting")
	row = s.template(t, id)
	if pending, _ := row["pendingVersion"].(map[string]any); str(pending, "purpose") != "" {
		t.Fatalf("a version from a file that names no purpose carries one: %v", pending)
	}
	if _, err := s.act(t, 0, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(row)}); err != nil {
		t.Fatalf("Use it: %v", err)
	}
	purposeIs(purposeTransactional, "Version four")
}

// TestUseJudgesAReadyTemplateUnderTheVersionsPurpose: a waiting version that
// names a purpose is judged by it when Use it would put it live on a ready
// template, as publishing it under that purpose would be (publishCheck). A
// marketing template's email with its unsubscribe link cannot go live as a
// transactional one, and the refusal writes nothing; the same template takes a
// transactional version that carries no such link, stays ready, and is
// transactional from then on.
func TestUseJudgesAReadyTemplateUnderTheVersionsPurpose(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	use := func(r int) (string, error) {
		return s.act(t, r, "campaignUsePackageVersion", map[string]any{"templateId": id, "expectedRevision": revisionOf(s.template(t, id))})
	}
	file := func(doc map[string]any) seedCall {
		return s.read(t, packageFiles(t, nil, map[string]packageTemplateFile{welcomePath: {"Welcome", doc}}))
	}

	// A marketing template, ready, with the unsubscribe link marketing needs.
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	row := s.template(t, id)
	s.save(t, 1, id, revisionOf(row), "publish", "Welcome", row["document"].(map[string]any))

	linked := file(withFilePurpose(emailVersion(t, "Version two"), purposeTransactional))
	wantOutcomes(t, s.seed(t, 0, linked), welcomePath+" waiting")
	row = s.template(t, id)
	if _, err := use(1); err == nil || !strings.Contains(err.Error(), transactionalLinkSentence) {
		t.Fatalf("Use of a transactional version with the unsubscribe link, on a ready template: %v", err)
	}
	if after := s.template(t, id); revisionOf(after) != revisionOf(row) || str(after, "status") != "ready" || str(after, "purpose") != "" || waiting(after) != linked.hashes[welcomePath] {
		t.Fatalf("a refused Use wrote the template: %v", after)
	}

	clean := file(withFilePurpose(withoutEngineLinks(t, emailVersion(t, "Version three")), purposeTransactional))
	wantOutcomes(t, s.seed(t, 0, clean), welcomePath+" waiting")
	revision, err := use(0)
	if err != nil {
		t.Fatalf("Use of a transactional version with no unsubscribe link: %v", err)
	}
	used := s.template(t, id)
	if revisionOf(used) != revision || str(used, "status") != "ready" || str(used, "purpose") != purposeTransactional || str(used, "subject") != "Version three" || waiting(used) != "" {
		t.Fatalf("after Use it: %v", used)
	}
}

// TestDismissNeverOffersTheSameVersionAgain: Dismiss records the waiting
// version's hash as seen and clears it, keeping the person's template and the
// revision of the last sync. The same file is then unchanged; a newer one waits.
func TestDismissNeverOffersTheSameVersionAgain(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	synced := revisionOf(s.template(t, id))
	edited := s.save(t, 1, id, synced, "save", "Welcome", personsEmail(t, "Edited by a person"))
	v2 := s.pkgFile(t, welcomePath, "Welcome", "Version two")
	s.seed(t, 0, v2)
	row := s.template(t, id)

	dismiss := func(revision string) (string, error) {
		return s.act(t, 0, "campaignDismissPackageVersion", map[string]any{"templateId": id, "expectedRevision": revision})
	}
	if _, err := dismiss(edited); err == nil || !strings.Contains(err.Error(), errTemplateChanged.Error()) {
		t.Fatalf("Dismiss on a revision the person did not read: %v", err)
	}
	revision, err := dismiss(revisionOf(row))
	if err != nil {
		t.Fatal(err)
	}
	after := s.template(t, id)
	if revisionOf(after) != revision || str(after, "subject") != "Edited by a person" || waiting(after) != "" ||
		!sameJSON(t, after["document"], row["document"]) || str(after, "htmlBody") != str(row, "htmlBody") {
		t.Fatalf("after Dismiss: %v", after)
	}
	s.wantSync(t, after, welcomePath, v2.hashes[welcomePath], synced)
	if _, err := dismiss(revision); err == nil || !strings.Contains(err.Error(), "nothing from the package is waiting") {
		t.Fatalf("Dismiss with nothing waiting: %v", err)
	}

	wantOutcomes(t, s.seed(t, 1, v2), welcomePath+" unchanged")
	if again := s.template(t, id); revisionOf(again) != revision || waiting(again) != "" {
		t.Fatal("the dismissed version was offered again")
	}
	v3 := s.pkgFile(t, welcomePath, "Welcome", "Version three")
	wantOutcomes(t, s.seed(t, 0, v3), welcomePath+" waiting")
	if newer := s.template(t, id); waiting(newer) != v3.hashes[welcomePath] || str(newer, "subject") != "Edited by a person" {
		t.Fatalf("a newer version: %v", newer)
	}
}

// TestAPersonsSaveCarriesTheSyncAndTheWait: what a package synced and what
// waits are the package sync's alone. A person's save, publish, archive and
// restore, a person's save of the waiting document itself, a composition's
// submit and a change of purpose all leave both as they were; so does a
// person's save of the brand kit.
func TestAPersonsSaveCarriesTheSyncAndTheWait(t *testing.T) {
	s := newSeedWorld(t)
	id := s.idFor(welcomePath)
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	s.save(t, 1, id, revisionOf(s.template(t, id)), "save", "Welcome", personsEmail(t, "Edited by a person"))
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version two"))
	row := s.template(t, id)
	sync, pending := row["packageSource"], row["pendingVersion"]
	if waiting(row) == "" {
		t.Fatal("nothing waits")
	}
	carried := func(step string) map[string]any {
		t.Helper()
		after := s.template(t, id)
		if !sameJSON(t, after["packageSource"], sync) || !sameJSON(t, after["pendingVersion"], pending) {
			t.Fatalf("%s: packageSource %v pendingVersion %v, want them as they were", step, after["packageSource"], after["pendingVersion"])
		}
		return after
	}

	edit := personsEmail(t, "Edited again")
	r := s.save(t, 0, id, revisionOf(row), "save", "Welcome", edit)
	carried("a save")
	theWaitingOne := pending.(map[string]any)["document"].(map[string]any)
	r = s.save(t, 1, id, r, "save", "Welcome", theWaitingOne)
	carried("a save of the waiting document")
	r = s.save(t, 0, id, r, "publish", "Welcome", theWaitingOne)
	carried("a publish")
	r = s.save(t, 1, id, r, "archive", "", nil)
	carried("an archive")
	s.save(t, 0, id, r, "restore", "", nil)
	row = carried("a restore")

	// MemQL writes the email: a composition starts in step with the template,
	// and its submit lands in place.
	c := composition{
		GoalID: "v1:work:goal:" + s.suffix, State: compositionWriting, StartedAt: time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC),
		BaseRevision: templateTime(row["createdAt"]), Request: compositionRequest{LayoutID: "builtin:confirmation", Name: "Welcome", RequestedBy: s.ownerID},
	}
	if _, err := s.workers[0].writeComposition(s.owner, s.account, id, c); err != nil {
		t.Fatal(err)
	}
	row = carried("starting a composition")
	stored, _ := compositionFromRow(row)
	doc, err := emaildoc.Parse(mustJSON(t, readyConfirmation(t)))
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := s.workers[1].renderTemplate(s.owner, templateRequest{templateID: id, accountID: s.account, name: "Welcome", action: "save", document: doc})
	if err != nil {
		t.Fatal(err)
	}
	if landed, _, err := s.workers[1].saveComposed(s.owner, composingTemplate{id: id, accountID: s.account, name: "Welcome", composition: stored}, rendered, nil); err != nil || landed != id {
		t.Fatalf("the composition's submit: %s %v", landed, err)
	}
	row = carried("a composition's submit")
	if str(row, "subject") != str(readyConfirmation(t), "subject") {
		t.Fatalf("the composition's email did not land: %v", row["subject"])
	}
	// A change of purpose writes the template back as it is under the new
	// purpose, and names neither either.
	s.classify(t, 0, id, revisionOf(row), purposeTransactional)
	if row = carried("a change of purpose"); str(row, "purpose") != purposeTransactional {
		t.Fatalf("the change of purpose did not land: %q", str(row, "purpose"))
	}

	// The brand kit: a person's save keeps the kit's sync record and what waits.
	kitV1, kitV2 := testBrandKit(t), testBrandKit(t)
	kitV2["follow"] = "Follow the package"
	s.seed(t, 0, s.read(t, packageFiles(t, kitV1, nil)))
	edited := testBrandKit(t)
	edited["follow"] = "Edited by a person"
	s.saveKit(t, 1, edited, revisionOf(s.kit(t)))
	s.seed(t, 0, s.read(t, packageFiles(t, kitV2, nil)))
	kitRow := s.kit(t)
	if waiting(kitRow) == "" {
		t.Fatal("nothing waits on the kit")
	}
	again := testBrandKit(t)
	again["follow"] = "Edited twice"
	s.saveKit(t, 0, again, revisionOf(kitRow))
	if after := s.kit(t); !sameJSON(t, after["packageSource"], kitRow["packageSource"]) || !sameJSON(t, after["pendingVersion"], kitRow["pendingVersion"]) ||
		str(after["kit"].(map[string]any), "follow") != "Edited twice" {
		t.Fatalf("a person's save of the kit: %v %v", after["packageSource"], after["pendingVersion"])
	}
}

// kit is the organization's brand kit as it is stored now.
func (s *seedWorld) kit(t *testing.T) map[string]any {
	t.Helper()
	row, found, err := s.workers[1].store.BrandKitForAccount(memql.ContextWithFreshRead(s.owner), s.account)
	if err != nil || !found {
		t.Fatalf("brandKitForAccount: %v %v %v", row, found, err)
	}
	return row
}

// saveKit is a person's save of the brand kit on replica r, holding revision.
func (s *seedWorld) saveKit(t *testing.T, r int, kit map[string]any, revision string) string {
	t.Helper()
	nodes, err := s.workers[r].handleSaveBrandKit(s.owner, map[string]any{"accountId": s.account, "kit": kit, "expectedRevision": revision}, 0)
	if err != nil {
		t.Fatalf("saving the kit on replica %d: %v", r, err)
	}
	return decodeBrandAnswer(t, nodes, "campaignBrandKitSaved").Revision
}

// TestTheKitFollowsTheSameRules: brand.json is seeded into the organization's
// kit by the same rules: created when there is none, unchanged, updated while
// nobody saved it since the sync, and otherwise waiting, with Use, Dismiss and
// a save that lands between the read and the write as for a template. A kit a
// person made before any package is never overwritten.
func TestTheKitFollowsTheSameRules(t *testing.T) {
	s := newSeedWorld(t)
	version := func(follow string) (map[string]any, seedCall) {
		kit := testBrandKit(t)
		kit["follow"] = follow
		return kit, s.read(t, packageFiles(t, kit, nil))
	}
	follow := func(row map[string]any) string { return str(row["kit"].(map[string]any), "follow") }

	_, v1 := version("Version one")
	wantOutcomes(t, s.seed(t, 0, v1), "brand.json created")
	row := s.kit(t)
	if follow(row) != "Version one" || !strings.HasPrefix(str(part(row["kit"].(map[string]any), "logo"), "src"), "data:image/png;base64,") {
		t.Fatalf("the seeded kit: %v", row["kit"])
	}
	s.wantSync(t, row, "brand.json", v1.hashes["brand.json"], revisionOf(row))
	wantOutcomes(t, s.seed(t, 1, v1), "brand.json unchanged")

	_, v2 := version("Version two")
	wantOutcomes(t, s.seed(t, 1, v2), "brand.json updated")
	row = s.kit(t)
	if follow(row) != "Version two" {
		t.Fatalf("the updated kit: %v", row["kit"])
	}
	s.wantSync(t, row, "brand.json", v2.hashes["brand.json"], revisionOf(row))
	synced := revisionOf(row)

	// A person saves the kit: the next file waits, and the person's kit stays.
	mine := testBrandKit(t)
	mine["follow"] = "Edited by a person"
	s.saveKit(t, 0, mine, synced)
	_, v3 := version("Version three")
	wantOutcomes(t, s.seed(t, 0, v3), "brand.json waiting")
	row = s.kit(t)
	if follow(row) != "Edited by a person" || waiting(row) != v3.hashes["brand.json"] {
		t.Fatalf("the kit after a person's save and a new file: %v, waiting %s", follow(row), waiting(row))
	}
	if pending := row["pendingVersion"].(map[string]any); str(pending["kit"].(map[string]any), "follow") != "Version three" || templateTime(str(pending, "at")).IsZero() {
		t.Fatalf("pendingVersion = %v", pending)
	}
	s.wantSync(t, row, "brand.json", v2.hashes["brand.json"], synced)
	wantOutcomes(t, s.seed(t, 1, v3), "brand.json unchanged")

	// Use it makes it the kit.
	if _, err := s.act(t, 1, "campaignUsePackageVersion", map[string]any{"accountId": s.account, "expectedRevision": synced}); err == nil || !strings.Contains(err.Error(), errBrandKitChanged.Error()) {
		t.Fatalf("Use on a revision the person did not read: %v", err)
	}
	used, err := s.act(t, 1, "campaignUsePackageVersion", map[string]any{"accountId": s.account, "expectedRevision": revisionOf(row)})
	if err != nil {
		t.Fatal(err)
	}
	row = s.kit(t)
	if revisionOf(row) != used || follow(row) != "Version three" || waiting(row) != "" {
		t.Fatalf("after Use it: %v, waiting %q", follow(row), waiting(row))
	}
	s.wantSync(t, row, "brand.json", v3.hashes["brand.json"], used)

	// Dismiss: the version is never offered again.
	mine["follow"] = "Edited again"
	edited := s.saveKit(t, 0, mine, used)
	_, v4 := version("Version four")
	wantOutcomes(t, s.seed(t, 0, v4), "brand.json waiting")
	row = s.kit(t)
	if _, err := s.act(t, 0, "campaignDismissPackageVersion", map[string]any{"accountId": s.account, "expectedRevision": edited}); err == nil {
		t.Fatal("Dismiss on a revision the person did not read was accepted")
	}
	dismissed, err := s.act(t, 0, "campaignDismissPackageVersion", map[string]any{"accountId": s.account, "expectedRevision": revisionOf(row)})
	if err != nil {
		t.Fatal(err)
	}
	row = s.kit(t)
	if revisionOf(row) != dismissed || follow(row) != "Edited again" || waiting(row) != "" {
		t.Fatalf("after Dismiss: %v, waiting %q", follow(row), waiting(row))
	}
	s.wantSync(t, row, "brand.json", v4.hashes["brand.json"], used)
	wantOutcomes(t, s.seed(t, 1, v4), "brand.json unchanged")

	// A person's save lands between the seed's read and its write: the kit is
	// untouched when the seed reads it, and the save still stands after.
	_, v5 := version("Version five")
	_, v6 := version("Version six")
	if _, err := s.act(t, 0, "campaignDismissPackageVersion", map[string]any{"accountId": s.account, "expectedRevision": revisionOf(row)}); err == nil {
		t.Fatal("Dismiss with nothing waiting was accepted")
	}
	wantOutcomes(t, s.seed(t, 0, v5), "brand.json waiting")
	row = s.kit(t)
	if _, err := s.act(t, 1, "campaignUsePackageVersion", map[string]any{"accountId": s.account, "expectedRevision": revisionOf(row)}); err != nil {
		t.Fatal(err)
	}
	untouched := s.kit(t)
	gate := s.workers[0].brandGate
	landed := false
	s.workers[0].brandGate = func(ctx context.Context, key string) (func(), error) {
		if key == s.account && !landed {
			landed = true
			mine["follow"] = "Saved during the seed"
			s.saveKit(t, 1, mine, revisionOf(untouched))
		}
		return gate(ctx, key)
	}
	wantOutcomes(t, s.seed(t, 0, v6), "brand.json waiting")
	s.workers[0].brandGate = gate
	row = s.kit(t)
	if !landed || follow(row) != "Saved during the seed" || waiting(row) != v6.hashes["brand.json"] {
		t.Fatalf("after the conflict: %v, waiting %q", follow(row), waiting(row))
	}
	s.wantSync(t, row, "brand.json", syncRecord(untouched)["contentHash"], revisionOf(untouched))

	// An organization whose kit a person made before any package: the
	// package's kit waits, and says which package it is from.
	other := s.suffix + "-other-org"
	s.createOrganization(t, other, "Hand-made brand")
	if _, err := s.workers[0].handleSaveBrandKit(s.owner, map[string]any{"accountId": other, "kit": mine, "expectedRevision": ""}, 0); err != nil {
		t.Fatal(err)
	}
	c := s.read(t, packageFiles(t, testBrandKit(t), nil))
	c.args["accountId"] = other
	wantOutcomes(t, s.seed(t, 1, c), "brand.json waiting")
	handMade, found, err := s.workers[0].store.BrandKitForAccount(memql.ContextWithFreshRead(s.owner), other)
	if err != nil || !found || follow(handMade) != "Saved during the seed" || waiting(handMade) != c.hashes["brand.json"] {
		t.Fatalf("the hand-made kit: %v %v", handMade, err)
	}
	if got := syncRecord(handMade); got["package"] != s.pkg || got["path"] != "brand.json" || got["contentHash"] != "" || got["syncedRevision"] != "" {
		t.Fatalf("the hand-made kit's sync record: %v", got)
	}
	if _, err := s.act(t, 0, "campaignDismissPackageVersion", map[string]any{"accountId": other, "expectedRevision": revisionOf(handMade)}); err != nil {
		t.Fatal(err)
	}
	wantOutcomes(t, s.seed(t, 0, c), "brand.json unchanged")
}

// TestSeedIsIdempotent: a seed run twice writes nothing the second time and
// makes one template per file. A deploy that stops part way leaves each row it
// touched whole, and running it again converges, with no duplicates.
func TestSeedIsIdempotent(t *testing.T) {
	s := newSeedWorld(t)
	files := map[string]packageTemplateFile{
		welcomePath: {"Welcome", emailVersion(t, "Welcome")},
		thanksPath:  {"Thanks", emailVersion(t, "Thanks")},
	}
	c := s.read(t, packageFiles(t, testBrandKit(t), files))
	wantOutcomes(t, s.seed(t, 0, c), "brand.json created", thanksPath+" created", welcomePath+" created")
	versions := func() map[string]int {
		return map[string]int{
			"kit":      s.versions(t, "v1:campaigns:brandKit", brandKitID(s.account)),
			thanksPath: s.versions(t, "v1:campaigns:template", s.idFor(thanksPath)), welcomePath: s.versions(t, "v1:campaigns:template", s.idFor(welcomePath)),
		}
	}
	first := versions()
	wantOutcomes(t, s.seed(t, 1, c), "brand.json unchanged", thanksPath+" unchanged", welcomePath+" unchanged")
	if again := versions(); !reflect.DeepEqual(again, first) || first[welcomePath] != 1 || first[thanksPath] != 1 || first["kit"] != 1 {
		t.Fatalf("versions after one seed %v, after two %v", first, again)
	}
	if n := s.packageTemplates(t); n != 2 {
		t.Fatalf("%d templates for two files", n)
	}

	// The next deploy adds a file and changes another, and stops part way: in
	// path order the new file comes first, and the deploy's context ends as the
	// seed reaches the changed one.
	files[thanksPath] = packageTemplateFile{"Thanks", emailVersion(t, "Thanks, again")}
	files[reorderPath] = packageTemplateFile{"Reorder", emailVersion(t, "Time to reorder")}
	next := s.read(t, packageFiles(t, testBrandKit(t), files))
	stopped, stop := context.WithCancel(s.deploy)
	defer stop()
	gate := s.workers[0].templateGate
	s.workers[0].templateGate = func(ctx context.Context, key string) (func(), error) {
		if key == s.idFor(thanksPath) {
			stop()
		}
		return gate(ctx, key)
	}
	lines, err := s.seedOn(t, 0, stopped, next)
	s.workers[0].templateGate = gate
	switch {
	case err == nil:
		wantOutcomes(t, lines, "brand.json unchanged", reorderPath+" created", thanksPath+" failed", welcomePath+" failed")
	case !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled"):
		t.Fatalf("the stopped seed: %v", err)
	}
	if !s.exists(t, s.idFor(reorderPath)) || s.versions(t, "v1:campaigns:template", s.idFor(reorderPath)) != 1 {
		t.Fatal("the file synced before the stop is not whole")
	}
	if str(s.template(t, s.idFor(thanksPath)), "subject") != "Thanks" {
		t.Fatal("the stopped seed wrote the file it stopped at")
	}

	// Run again: it converges, with one template per file.
	wantOutcomes(t, s.seed(t, 1, next), "brand.json unchanged", reorderPath+" unchanged", thanksPath+" updated", welcomePath+" unchanged")
	wantOutcomes(t, s.seed(t, 0, next), "brand.json unchanged", reorderPath+" unchanged", thanksPath+" unchanged", welcomePath+" unchanged")
	if n := s.packageTemplates(t); n != 3 {
		t.Fatalf("%d templates for three files", n)
	}
	if got := versions(); got[welcomePath] != 1 || got[thanksPath] != 2 || got["kit"] != 1 || s.versions(t, "v1:campaigns:template", s.idFor(reorderPath)) != 1 {
		t.Fatalf("versions after converging: %v", got)
	}
}
