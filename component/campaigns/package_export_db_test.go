package campaigns

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/compose/emaildoc"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// package_export_db_test.go -- an organization's emails exported as the files
// of a package's email/ folder (campaignExportEmail), against real engines on
// the DB lane, through the builtin as a client calls it: the files and their
// pictures, the sync stamp on each row, the slugs, the pictures the caller
// cannot read, the answer's limit, a save that lands while the export works,
// and the round trip: the files the export wrote, deployed back as a package
// does, change nothing. The world is package_seed_db_test.go's.

// exportOn runs campaignExportEmail through replica r's engine as ctx, for the
// world's organization and package, and answers its one row.
func (s *seedWorld) exportOn(t *testing.T, r int, ctx context.Context, args map[string]any) (map[string]any, error) {
	t.Helper()
	call := map[string]any{"accountId": s.account, "package": s.pkg}
	maps.Copy(call, args)
	rendered, err := langparser.RenderCall("campaignExportEmail", call)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.engines[r].Execute(ctx, "builtin "+rendered)
	if err != nil {
		return nil, err
	}
	rows := memql.MaterializeRows(res)
	if len(rows) != 1 {
		t.Fatalf("the export answered %d rows: %v", len(rows), rows)
	}
	return rows[0], nil
}

func (s *seedWorld) export(t *testing.T, r int, args map[string]any) map[string][]byte {
	t.Helper()
	answer, err := s.exportOn(t, r, s.owner, args)
	if err != nil {
		t.Fatalf("the export on replica %d: %v", r, err)
	}
	return exportedFiles(t, answer)
}

// exportedFiles is an answer's files by path.
func exportedFiles(t *testing.T, answer map[string]any) map[string][]byte {
	t.Helper()
	list, ok := answer["files"].([]any)
	if !ok {
		t.Fatalf("the export answered no files: %v", answer)
	}
	out := map[string][]byte{}
	for _, item := range list {
		file, _ := item.(map[string]any)
		data, err := base64.StdEncoding.DecodeString(str(file, "base64"))
		if err != nil {
			t.Fatalf("%s: %v", str(file, "path"), err)
		}
		if _, twice := out[str(file, "path")]; twice {
			t.Fatalf("the export wrote %s twice", str(file, "path"))
		}
		out[str(file, "path")] = data
	}
	return out
}

// unzipped is the files of an answer's ZIP by path.
func unzipped(t *testing.T, answer map[string]any) map[string][]byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(str(answer, "zip"))
	if err != nil || len(raw) == 0 {
		t.Fatalf("the export answered no ZIP: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, f := range reader.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = data
	}
	return out
}

// emailTree is the email/ folder the files make, rooted where a package's
// reader roots it.
func emailTree(t *testing.T, files map[string][]byte) fstest.MapFS {
	t.Helper()
	tree := fstest.MapFS{}
	for p, data := range files {
		rel, ok := strings.CutPrefix(p, "email/")
		if !ok {
			t.Fatalf("%s is not in the email folder", p)
		}
		tree[rel] = &fstest.MapFile{Data: data}
	}
	return tree
}

func templatePaths(files map[string][]byte) []string {
	var out []string
	for p := range files {
		if strings.HasSuffix(p, ".email.json") {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// TestExportWritesFilesAndPictures: a template is its file, named for it, with
// every picture a file beside it that the file names as file:, and the kit is
// brand.json with its pictures under brand/. The files read back as a package
// with no problem, and each row records the file it now is, with that file's
// hash and the revision the export read; nothing waits. The same export again,
// as a ZIP, holds the same files and writes no version.
func TestExportWritesFilesAndPictures(t *testing.T) {
	s := newSeedWorld(t)
	id := s.suffix + "-welcome"
	saved := s.save(t, 0, id, "", "save", "Welcome back", personsEmail(t, "Welcome aboard"))
	s.saveKit(t, 1, testBrandKit(t), "")
	kitBefore := s.kit(t)

	files := s.export(t, 0, map[string]any{"templateIds": []any{id}, "brandKit": true})
	const file = "email/templates/welcome-back.email.json"
	var body map[string]any
	if err := json.Unmarshal(files[file], &body); err != nil {
		t.Fatalf("%s: %v (files %v)", file, err, slices.Sorted(maps.Keys(files)))
	}
	if body["name"] != "Welcome back" || body["subject"] != "Welcome aboard" {
		t.Fatalf("the template file says name %v, subject %v", body["name"], body["subject"])
	}
	if bytes.Contains(files[file], []byte("data:image")) || bytes.Contains(files[file], []byte("artifact:")) {
		t.Fatal("a picture stayed inside the template file")
	}
	picture, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(pictureURI(t), "data:image/png;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	var beside []string
	for p, data := range files {
		if strings.HasPrefix(p, "email/templates/welcome-back/") {
			beside = append(beside, p)
			if !bytes.Equal(data, picture) {
				t.Errorf("%s is not the picture the template holds", p)
			}
			if !bytes.Contains(files[file], []byte(`"file:`+strings.TrimPrefix(p, "email/")+`"`)) {
				t.Errorf("the template file does not name %s", p)
			}
		}
	}
	if len(beside) != 2 {
		t.Fatalf("the template's pictures are %v, want its logo and its hero", beside)
	}
	if files["email/brand.json"] == nil || bytes.Contains(files["email/brand.json"], []byte("data:image")) {
		t.Fatal("the brand kit is not brand.json with its pictures beside it")
	}
	for p := range files {
		if strings.HasPrefix(p, "email/") && !strings.HasPrefix(p, "email/templates/") && p != "email/brand.json" && !strings.HasPrefix(p, "email/brand/") {
			t.Errorf("the export wrote %s, outside a package's email files", p)
		}
	}

	templates, kit, problems, err := emaildoc.ReadPackageEmail(emailTree(t, files))
	if err != nil || len(problems) > 0 || len(templates) != 1 || kit == nil {
		t.Fatalf("the files read back as %d templates, kit %v, problems %+v, %v", len(templates), kit != nil, problems, err)
	}
	if templates[0].Path != "templates/welcome-back.email.json" || templates[0].Name != "Welcome back" {
		t.Fatalf("read back as %s %q", templates[0].Path, templates[0].Name)
	}
	row, kitRow := s.template(t, id), s.kit(t)
	s.wantSync(t, row, "templates/welcome-back.email.json", templates[0].Hash, saved)
	s.wantSync(t, kitRow, "brand.json", kit.Hash, revisionOf(kitBefore))
	if waiting(row) != "" || waiting(kitRow) != "" {
		t.Fatal("the export left a version waiting")
	}
	if str(row, "subject") != "Welcome aboard" || !sameJSON(t, kitRow["kit"], kitBefore["kit"]) {
		t.Fatal("the stamp changed what the template or the kit holds")
	}

	versions := s.versions(t, "v1:campaigns:template", id)
	answer, err := s.exportOn(t, 1, s.owner, map[string]any{"templateIds": []any{id}, "brandKit": true, "asZip": true})
	if err != nil {
		t.Fatal(err)
	}
	if again := unzipped(t, answer); !reflect.DeepEqual(again, files) {
		t.Fatalf("the ZIP holds %v, the files were %v", slices.Sorted(maps.Keys(again)), slices.Sorted(maps.Keys(files)))
	}
	if n := s.versions(t, "v1:campaigns:template", id); n != versions {
		t.Errorf("exporting the same template again wrote %d versions", n-versions)
	}
}

// TestExportThenSeedChangesNothing: every template that is not archived and
// the kit, exported and deployed back exactly as a package carries them, are
// unchanged: no version, no new template, nothing waiting. A template the
// package made keeps the file it came from.
func TestExportThenSeedChangesNothing(t *testing.T) {
	s := newSeedWorld(t)
	s.seed(t, 0, s.pkgFile(t, welcomePath, "Welcome", "Version one"))
	mine := s.suffix + "-mine"
	s.save(t, 1, mine, "", "save", "Order shipped", personsEmail(t, "Your order shipped"))
	gone := s.suffix + "-gone"
	s.save(t, 0, gone, s.save(t, 0, gone, "", "save", "Old news", personsEmail(t, "Old news")), "archive", "", nil)
	s.saveKit(t, 0, testBrandKit(t), "")

	files := s.export(t, 1, map[string]any{"brandKit": true})
	if got, want := templatePaths(files), []string{"email/templates/order-shipped.email.json", "email/templates/welcome.email.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the export wrote %v, want %v", got, want)
	}
	ids := []string{s.idFor(welcomePath), mine}
	before := map[string]int{}
	for _, id := range ids {
		before[id] = s.versions(t, "v1:campaigns:template", id)
	}
	kitVersions := s.versions(t, "v1:campaigns:brandKit", brandKitID(s.account))

	wantOutcomes(t, s.seed(t, 0, s.read(t, emailTree(t, files))),
		"brand.json unchanged", "templates/order-shipped.email.json unchanged", "templates/welcome.email.json unchanged")
	for _, id := range ids {
		if n := s.versions(t, "v1:campaigns:template", id); n != before[id] || waiting(s.template(t, id)) != "" {
			t.Errorf("template %s: %d versions after the deploy, %d before, waiting %q", id, n, before[id], waiting(s.template(t, id)))
		}
	}
	if n := s.versions(t, "v1:campaigns:brandKit", brandKitID(s.account)); n != kitVersions {
		t.Errorf("the kit has %d versions after the deploy, %d before", n, kitVersions)
	}
	if n := s.packageTemplates(t); n != 2 {
		t.Errorf("the package syncs %d templates, want the two exported", n)
	}
}

// TestExportSlugsAreStableAndUnique: a template with no file of its own is
// named for its name, kept unique in the package with -2, -3 against the files
// of the same export and the files the package already holds; once exported it
// keeps its file. A template another package syncs is that package's, and an
// export to this one refuses it.
func TestExportSlugsAreStableAndUnique(t *testing.T) {
	s := newSeedWorld(t)
	first, second, third, odd := s.suffix+"-first", s.suffix+"-second", s.suffix+"-third", s.suffix+"-odd"
	s.save(t, 0, first, "", "save", "Welcome!", personsEmail(t, "One"))
	s.save(t, 1, second, "", "save", "welcome", personsEmail(t, "Two"))
	s.save(t, 0, third, "", "save", "Welcome", personsEmail(t, "Three"))
	s.save(t, 1, odd, "", "save", "!!!", personsEmail(t, "Four"))

	if got := templatePaths(s.export(t, 0, map[string]any{"templateIds": []any{first, second}})); !reflect.DeepEqual(got, []string{"email/templates/welcome-2.email.json", "email/templates/welcome.email.json"}) {
		t.Fatalf("two templates named alike were written as %v", got)
	}
	if syncRecord(s.template(t, first))["path"] != "templates/welcome.email.json" || syncRecord(s.template(t, second))["path"] != "templates/welcome-2.email.json" {
		t.Fatalf("the slugs went to the templates in another order: %v %v", syncRecord(s.template(t, first)), syncRecord(s.template(t, second)))
	}
	if got := templatePaths(s.export(t, 1, map[string]any{"templateIds": []any{second}})); !reflect.DeepEqual(got, []string{"email/templates/welcome-2.email.json"}) {
		t.Fatalf("exported alone, the second template was written as %v", got)
	}
	if got := templatePaths(s.export(t, 0, map[string]any{"templateIds": []any{third, odd}})); !reflect.DeepEqual(got, []string{"email/templates/email.email.json", "email/templates/welcome-3.email.json"}) {
		t.Fatalf("a third Welcome and a name with no letters were written as %v", got)
	}
	if got := templatePaths(s.export(t, 1, nil)); len(got) != 4 || !slices.Contains(got, "email/templates/welcome-3.email.json") {
		t.Fatalf("exporting them all wrote %v", got)
	}

	other := *s
	other.pkg = "other-site"
	if _, err := other.exportOn(t, 0, s.owner, map[string]any{"templateIds": []any{first}}); err == nil || !strings.Contains(err.Error(), `synced from the package "`+s.pkg+`"`) {
		t.Fatalf("an export to another package of a template this one syncs: %v", err)
	}
}

// TestExportRefusesAnUnreadablePicture: a Library picture is read as the
// person who exports. One they cannot read refuses the export by the
// template's name and the picture, and stamps nothing; the person who can read
// it exports the picture itself, as a file beside the template.
func TestExportRefusesAnUnreadablePicture(t *testing.T) {
	s := newSeedWorld(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	s.engines[0].InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	uploaderID, colleagueID := s.suffix+"-uploader", s.suffix+"-colleague"
	for _, user := range []string{uploaderID, colleagueID} {
		s.seedUser(t, user, "writer")
		s.seedMember(t, user, s.account)
	}
	uploader, colleague := layoutActor(uploaderID, auth.RoleWriter), layoutActor(colleagueID, auth.RoleWriter)
	data := previewPNG(t, 6, 4)
	artifact, _ := s.uploadPicture(t, uploader, uploaderID, s.suffix+"-file", data)

	doc := personsEmail(t, "A picture")
	setBlock(t, doc, "hero", func(b map[string]any) { b["src"] = "artifact:" + artifact })
	id := s.suffix + "-picture"
	nodes, err := s.workers[0].handleSaveTemplate(uploader, map[string]any{"templateId": id, "accountId": s.account, "name": "Picture email", "content": doc, "expectedRevision": "", "action": "save"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	saved := decodeSaved(t, nodes).Revision

	if _, err := s.exportOn(t, 1, colleague, map[string]any{"templateIds": []any{id}}); err == nil || !strings.Contains(err.Error(), "Picture email") || !strings.Contains(err.Error(), "artifact:") {
		t.Fatalf("the colleague's export of a picture they cannot read: %v", err)
	}
	if row := s.template(t, id); revisionOf(row) != saved || syncRecord(row) != nil {
		t.Fatalf("a refused export stamped the template: %v", row)
	}

	answer, err := s.exportOn(t, 0, uploader, map[string]any{"templateIds": []any{id}})
	if err != nil {
		t.Fatal(err)
	}
	files := exportedFiles(t, answer)
	var hero []string
	for p, got := range files {
		if strings.HasPrefix(p, "email/templates/picture-email/hero-") {
			hero = append(hero, p)
			if !bytes.Equal(got, data) {
				t.Errorf("%s is not the Library picture", p)
			}
		}
	}
	if len(hero) != 1 {
		t.Fatalf("the uploader's export wrote the hero as %v", hero)
	}
}

// TestExportCapsTheAnswer: an export larger than an answer may be is refused
// with its sentence, and stamps nothing.
func TestExportCapsTheAnswer(t *testing.T) {
	s := newSeedWorld(t)
	id := s.suffix + "-welcome"
	s.save(t, 0, id, "", "save", "Welcome", personsEmail(t, "Welcome"))
	previous := maxExportAnswerBytes
	maxExportAnswerBytes = 1024
	t.Cleanup(func() { maxExportAnswerBytes = previous })

	if _, err := s.exportOn(t, 0, s.owner, map[string]any{"templateIds": []any{id}}); err == nil || !strings.Contains(err.Error(), errExportTooLarge.Error()) {
		t.Fatalf("an export past the limit: %v", err)
	}
	if syncRecord(s.template(t, id)) != nil {
		t.Fatal("an export refused for its size stamped the template")
	}
	maxExportAnswerBytes = previous
	if got := templatePaths(s.export(t, 1, map[string]any{"templateIds": []any{id}})); len(got) != 1 {
		t.Fatalf("within the limit the export wrote %v", got)
	}
}

// TestExportRefusesATemplateSavedWhileItIsExported: the stamp records the file
// the export wrote, so a save that lands between the export's read and its
// stamp is never stamped over: the export is refused, and the person's save
// stands with no sync record.
func TestExportRefusesATemplateSavedWhileItIsExported(t *testing.T) {
	s := newSeedWorld(t)
	id := s.suffix + "-welcome"
	saved := s.save(t, 0, id, "", "save", "Welcome", personsEmail(t, "Version one"))
	gate := s.workers[0].templateGate
	landed := false
	s.workers[0].templateGate = func(ctx context.Context, key string) (func(), error) {
		if key == id && !landed {
			landed = true
			s.save(t, 1, id, saved, "save", "Welcome", personsEmail(t, "Saved during the export"))
		}
		return gate(ctx, key)
	}
	t.Cleanup(func() { s.workers[0].templateGate = gate })

	if _, err := s.exportOn(t, 0, s.owner, map[string]any{"templateIds": []any{id}}); err == nil || !strings.Contains(err.Error(), errExportChanged.Error()) {
		t.Fatalf("an export of a template saved meanwhile: %v", err)
	}
	row := s.template(t, id)
	if !landed || str(row, "subject") != "Saved during the export" || syncRecord(row) != nil {
		t.Fatalf("after the refused export: subject %q, sync %v", str(row, "subject"), syncRecord(row))
	}
}

// TestExportWritesThePurpose: every exported template file names the purpose
// its template has (marketing for one that has none), right after its name, so
// the files say what each email is for (owner's decision 2026-11-28). Deployed
// back they change nothing; deployed into another organization they make
// templates with the same purposes.
func TestExportWritesThePurpose(t *testing.T) {
	s := newSeedWorld(t)
	order := s.suffix + "-order"
	saved := s.save(t, 0, order, "", "save", "Order shipped", withoutEngineLinks(t, personsEmail(t, "Your order shipped")))
	s.classify(t, 1, order, saved, purposeTransactional)
	s.save(t, 1, s.suffix+"-news", "", "save", "News", personsEmail(t, "News"))

	files := s.export(t, 0, nil)
	want := map[string]string{"templates/news.email.json": purposeMarketing, "templates/order-shipped.email.json": purposeTransactional}
	for file, purpose := range want {
		head := []byte("{\n  \"name\": ")
		data := files["email/"+file]
		if !bytes.HasPrefix(data, head) || !bytes.Contains(data, []byte(",\n  \"purpose\": \""+purpose+"\",\n")) {
			t.Fatalf("%s is not written with its purpose %s:\n%.200s", file, purpose, data)
		}
	}
	back := s.read(t, emailTree(t, files))
	for _, item := range back.args["templates"].([]any) {
		f := item.(map[string]any)
		if got := str(f, "purpose"); got != want[str(f, "path")] {
			t.Fatalf("%s reads back as purpose %q", str(f, "path"), got)
		}
	}
	wantOutcomes(t, s.seed(t, 0, back), "templates/news.email.json unchanged", "templates/order-shipped.email.json unchanged")

	other := s.suffix + "-second-org"
	s.createOrganization(t, other, "Second client")
	into := seedCall{args: maps.Clone(back.args), hashes: back.hashes}
	into.args["accountId"] = other
	wantOutcomes(t, s.seed(t, 1, into), "templates/news.email.json created", "templates/order-shipped.email.json created")
	for file, purpose := range want {
		if got := str(s.template(t, packageTemplateID(other, s.pkg, file)), "purpose"); got != purpose {
			t.Errorf("%s made a template in the second organization whose purpose is %q, want %q", file, got, purpose)
		}
	}
}

// TestThePackageReadsAreTheOrganizations: templateForPackage and
// templatesForAccount, the reads a deploy and an export find a package's
// templates through, carry no creator conjunct on purpose (tierDecidesTheRead,
// component/memql/rowauthz_enforce_gate_test.go): the template's account tier
// decides who reads the rows. A colleague who made none of the organization's
// templates reads the one a person exported, a deploy that colleague confirms
// finds it by its file rather than making a second template, and their export
// lists it as the file it was exported as. A member of another organization
// reads none of it.
func TestThePackageReadsAreTheOrganizations(t *testing.T) {
	s := newSeedWorld(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	s.engines[0].InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	rivalOrg := s.suffix + "-rival-org"
	s.createOrganization(t, rivalOrg, "Rival client")
	colleagueID, rivalID := s.suffix+"-colleague", s.suffix+"-rival"
	s.seedUser(t, colleagueID, "writer")
	s.seedMember(t, colleagueID, s.account)
	s.seedUser(t, rivalID, "writer")
	s.seedMember(t, rivalID, rivalOrg)
	colleague, rival := layoutActor(colleagueID, auth.RoleWriter), layoutActor(rivalID, auth.RoleWriter)

	// A person's template, exported: the row records the file it now is, under
	// the person's own id, not the id a seed makes for the file.
	mine := s.suffix + "-mine"
	s.save(t, 0, mine, "", "save", "Order shipped", personsEmail(t, "Your order shipped"))
	files := s.export(t, 0, nil)
	const exported = "email/templates/order-shipped.email.json"
	if got := templatePaths(files); !reflect.DeepEqual(got, []string{exported}) {
		t.Fatalf("the export wrote %v", got)
	}
	file := strings.TrimPrefix(exported, "email/")

	// The two reads as a client calls them, on the other replica.
	read := func(ctx context.Context, name string, args map[string]any) []string {
		t.Helper()
		rendered, err := langparser.RenderCall(name, args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.engines[1].Execute(memql.ContextWithFreshRead(ctx), "query "+rendered)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var ids []string
		for _, row := range memql.MaterializeRows(res) {
			ids = append(ids, bare(str(row, "id")))
		}
		return ids
	}
	byFile := map[string]any{"accountId": s.account, "package": s.pkg, "path": file}
	byAccount := map[string]any{"accountId": s.account}
	if got := read(colleague, "templateForPackage", byFile); !reflect.DeepEqual(got, []string{mine}) {
		t.Fatalf("the colleague's templateForPackage answered %v, want the exported template %s", got, mine)
	}
	if got := read(colleague, "templatesForAccount", byAccount); !reflect.DeepEqual(got, []string{mine}) {
		t.Fatalf("the colleague's templatesForAccount answered %v, want the organization's one template %s", got, mine)
	}
	if got := read(rival, "templateForPackage", byFile); len(got) != 0 {
		t.Errorf("a member of another organization read %v through templateForPackage", got)
	}
	if got := read(rival, "templatesForAccount", byAccount); len(got) != 0 {
		t.Errorf("a member of another organization read %v through templatesForAccount", got)
	}

	// A deploy the colleague confirms brings the same file back: it finds the
	// person's template by its file and leaves it alone, and makes no second one.
	versions := s.versions(t, "v1:campaigns:template", mine)
	lines, err := s.seedOn(t, 1, auth.ContextWithInternalOrigin(colleague), s.read(t, emailTree(t, files)))
	if err != nil {
		t.Fatalf("the colleague's deploy: %v", err)
	}
	wantOutcomes(t, lines, file+" unchanged")
	if n, copied := s.packageTemplates(t), s.exists(t, s.idFor(file)); n != 1 || copied || s.versions(t, "v1:campaigns:template", mine) != versions {
		t.Fatalf("after the colleague's deploy: %d templates sync the package, a seeded copy exists %v, %d versions of the person's (was %d)",
			n, copied, s.versions(t, "v1:campaigns:template", mine), versions)
	}

	// The colleague's own export lists the person's template, as its file.
	answer, err := s.exportOn(t, 1, colleague, nil)
	if err != nil {
		t.Fatalf("the colleague's export: %v", err)
	}
	if got := templatePaths(exportedFiles(t, answer)); !reflect.DeepEqual(got, []string{exported}) {
		t.Fatalf("the colleague's export wrote %v, want %s", got, exported)
	}
}
