package emaildoc

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// pngFile is the bytes of a small PNG. Different sides make different files.
func pngFile(t *testing.T, side int) []byte {
	t.Helper()
	_, payload, _ := strings.Cut(testPNG(t, side, false), ";base64,")
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// padded is a PNG followed by n zero bytes: still a PNG to every reader, of a
// size the test chooses. fill makes two files with the same size differ.
func padded(t *testing.T, side, n int, fill byte) []byte {
	t.Helper()
	return append(pngFile(t, side), bytes.Repeat([]byte{fill}, n)...)
}

// templateFile writes a document as a template file: the canonical bytes with
// the top-level name.
func templateFile(t *testing.T, doc Document, name string) []byte {
	t.Helper()
	data, err := doc.JSON()
	if err != nil {
		t.Fatal(err)
	}
	return withName(name, data)
}

func welcomeDoc(t *testing.T, heroSrc string) Document {
	t.Helper()
	doc := layoutOrFail(t, "builtin:announcement")
	hero := findBlock(doc.Blocks, "hero")
	if hero == nil {
		t.Fatal("the announcement layout has no hero")
	}
	hero.Src = heroSrc
	return doc
}

func customDoc(subject string) Document {
	return Document{Subject: subject, TextBody: "Hello."}
}

func problemFor(problems []PackageProblem, path string) *PackageProblem {
	for i := range problems {
		if problems[i].Path == path {
			return &problems[i]
		}
	}
	return nil
}

func TestReadPackageEmailInlinesPictures(t *testing.T) {
	png := pngFile(t, 4)
	tree := fstest.MapFS{
		"templates/welcome.email.json": {Data: templateFile(t, welcomeDoc(t, "file:templates/welcome/hero.png"), "Welcome")},
		"templates/welcome/hero.png":   {Data: png},
		"templates/plain.email.json":   {Data: templateFile(t, customDoc("Plain"), "Plain note")},
		"templates/welcome/notes.txt":  {Data: []byte("ignored")},
		"templates/readme.md":          {Data: []byte("ignored")},
		"brand.json":                   {Data: brandFile(t, "file:brand/logo.png")},
		"brand/logo.png":               {Data: png},
	}
	templates, kit, problems, err := ReadPackageEmail(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 0 {
		t.Fatalf("problems: %+v", problems)
	}
	if len(templates) != 2 || templates[0].Path != "templates/plain.email.json" || templates[1].Path != "templates/welcome.email.json" {
		t.Fatalf("templates not in path order: %+v", templates)
	}
	welcome := templates[1]
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	if got := findBlock(welcome.Document.Blocks, "hero").Src; got != want {
		t.Fatalf("hero src = %.60s, want the inlined picture", got)
	}
	if welcome.Slug != "welcome" || welcome.Name != "Welcome" {
		t.Fatalf("slug/name = %q/%q", welcome.Slug, welcome.Name)
	}
	if !bytes.Contains(welcome.JSON, []byte(`"name": "Welcome"`)) || bytes.Contains(welcome.JSON, []byte("file:")) {
		t.Fatalf("json should carry the name and inlined pictures: %.200s", welcome.JSON)
	}
	if welcome.Hash != hashOf(welcome.JSON) || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(welcome.Hash) {
		t.Fatalf("hash = %q", welcome.Hash)
	}
	if kit == nil || kit.Kit.Logo.Src != want || kit.Hash != hashOf(kit.JSON) {
		t.Fatalf("kit = %+v", kit)
	}
}

// brandFile is testKit as a brand.json whose logo is the given reference.
func brandFile(t *testing.T, logo string) []byte {
	t.Helper()
	k := testKit(t)
	k.Logo.Src = logo
	k.Signature = nil
	k.Social = []Link{{Network: "Instagram", Href: "https://instagram.com/northwind"}}
	data, err := k.JSON()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReadPackageEmailRefusesTraversalAndArtifacts(t *testing.T) {
	png := pngFile(t, 4)
	const path = "templates/x.email.json"
	for _, src := range []string{"file:../x.png", "file:/abs.png", `file:a\b.png`, "artifact:abc", "file:templates/x/missing.png", "file:templates/x/dir", "file:templates/x/link.png"} {
		tree := fstest.MapFS{
			path:                        {Data: templateFile(t, welcomeDoc(t, src), "X")},
			"x.png":                     {Data: png},
			"abs.png":                   {Data: png},
			"templates/x/dir/inner.png": {Data: png},
			"templates/x/link.png":      {Data: png, Mode: fs.ModeSymlink},
		}
		templates, _, problems, err := ReadPackageEmail(tree)
		if err != nil {
			t.Fatal(err)
		}
		if len(templates) != 0 {
			t.Errorf("%s: the template should be left out", src)
		}
		p := problemFor(problems, path)
		if p == nil || p.Message == "" || !strings.Contains(p.Message, src) {
			t.Errorf("%s: problems = %+v", src, problems)
		}
	}
	// A broken kit is a problem too, and it names brand.json.
	_, kit, problems, _ := ReadPackageEmail(fstest.MapFS{"brand.json": {Data: brandFile(t, "file:brand/none.png")}})
	if kit != nil || problemFor(problems, "brand.json") == nil {
		t.Fatalf("kit = %+v, problems = %+v", kit, problems)
	}
}

func TestReadPackageEmailLimits(t *testing.T) {
	const path = "templates/x.email.json"
	one := func(tree fstest.MapFS) ([]PackageTemplate, []PackageProblem) {
		templates, _, problems, err := ReadPackageEmail(tree)
		if err != nil {
			t.Fatal(err)
		}
		return templates, problems
	}

	// An oversize picture.
	templates, problems := one(fstest.MapFS{
		path:                  {Data: templateFile(t, welcomeDoc(t, "file:templates/x/big.png"), "X")},
		"templates/x/big.png": {Data: padded(t, 4, MaxImageBytes, 0)},
	})
	if len(templates) != 0 || problemFor(problems, path) == nil || !strings.Contains(problems[0].Message, "1 MiB") {
		t.Errorf("oversize: %+v %+v", templates, problems)
	}

	// A ninth picture.
	doc := welcomeDoc(t, "file:templates/x/p0.png")
	tree := fstest.MapFS{"templates/x/p0.png": {Data: pngFile(t, 4)}}
	for i := 1; i <= 8; i++ {
		b := *findBlock(doc.Blocks, "hero")
		b.ID = fmt.Sprintf("extra-%d", i)
		b.Src = fmt.Sprintf("file:templates/x/p%d.png", i)
		doc.Blocks = append(doc.Blocks, b)
		tree[fmt.Sprintf("templates/x/p%d.png", i)] = &fstest.MapFile{Data: pngFile(t, 4+i)}
	}
	tree[path] = &fstest.MapFile{Data: templateFile(t, doc, "X")}
	templates, problems = one(tree)
	if len(templates) != 0 || problemFor(problems, path) == nil || !strings.Contains(problems[0].Message, "8 pictures") {
		t.Errorf("ninth picture: %+v %+v", templates, problems)
	}
	// Eight are fine.
	tree[path] = &fstest.MapFile{Data: templateFile(t, Document{
		Subject: doc.Subject, Layout: doc.Layout, Theme: doc.Theme, Blocks: doc.Blocks[:len(doc.Blocks)-1],
	}, "X")}
	if templates, problems = one(tree); len(templates) != 1 {
		t.Errorf("eight pictures: %+v %+v", templates, problems)
	}

	// A document over 2 MiB once pictures are inlined.
	doc = welcomeDoc(t, "file:templates/x/p0.png")
	tree = fstest.MapFS{"templates/x/p0.png": {Data: padded(t, 4, 400000, 0)}}
	for i := 1; i < 8; i++ {
		b := *findBlock(doc.Blocks, "hero")
		b.ID = fmt.Sprintf("extra-%d", i)
		b.Src = fmt.Sprintf("file:templates/x/p%d.png", i)
		doc.Blocks = append(doc.Blocks, b)
		tree[fmt.Sprintf("templates/x/p%d.png", i)] = &fstest.MapFile{Data: padded(t, 4, 400000, byte(i))}
	}
	tree[path] = &fstest.MapFile{Data: templateFile(t, doc, "X")}
	templates, problems = one(tree)
	if len(templates) != 0 || problemFor(problems, path) == nil || !strings.Contains(problems[0].Message, "2 MiB") {
		t.Errorf("2 MiB: %+v %+v", templates, problems)
	}

	// 201 templates: 200 are read, the last is a problem.
	tree = fstest.MapFS{}
	for i := 0; i < 201; i++ {
		tree[fmt.Sprintf("templates/t%03d.email.json", i)] = &fstest.MapFile{Data: templateFile(t, customDoc("S"), "T")}
	}
	templates, problems = one(tree)
	if len(templates) != 200 || len(problems) != 1 || problems[0].Path != "templates/t200.email.json" || !strings.Contains(problems[0].Message, "200") {
		t.Errorf("201 templates: %d read, %+v", len(templates), problems)
	}

	// Slugs, and a name that is not a name.
	tree = fstest.MapFS{
		"templates/Bad_Slug.email.json":                        {Data: templateFile(t, customDoc("S"), "T")},
		"templates/-lead.email.json":                           {Data: templateFile(t, customDoc("S"), "T")},
		"templates/" + strings.Repeat("a", 81) + ".email.json": {Data: templateFile(t, customDoc("S"), "T")},
		"templates/noname.email.json":                          {Data: []byte(`{"subject":"S","textBody":"x","htmlBody":""}`)},
		"templates/longname.email.json":                        {Data: templateFile(t, customDoc("S"), strings.Repeat("n", 201))},
		"templates/ok-1.email.json":                            {Data: templateFile(t, customDoc("S"), "T")},
	}
	templates, problems = one(tree)
	if len(templates) != 1 || templates[0].Slug != "ok-1" || len(problems) != 5 {
		t.Errorf("slugs: %+v %+v", templates, problems)
	}
}

func TestPackageHashCoversPictures(t *testing.T) {
	read := func(fill byte) string {
		tree := fstest.MapFS{
			"templates/x.email.json": {Data: templateFile(t, welcomeDoc(t, "file:templates/x/hero.png"), "X")},
			"templates/x/hero.png":   {Data: padded(t, 4, 3, fill)},
		}
		templates, _, problems, err := ReadPackageEmail(tree)
		if err != nil || len(problems) != 0 || len(templates) != 1 {
			t.Fatalf("%v %+v", err, problems)
		}
		return templates[0].Hash
	}
	if read(0) != read(0) {
		t.Fatal("the hash is not stable")
	}
	if read(0) == read(1) {
		t.Fatal("changing one picture byte must change the hash")
	}
	// The name is part of the hash.
	hash := func(name string) string {
		tree := fstest.MapFS{"templates/x.email.json": {Data: templateFile(t, customDoc("S"), name)}}
		templates, _, _, _ := ReadPackageEmail(tree)
		return templates[0].Hash
	}
	if hash("A") == hash("B") {
		t.Fatal("the name must change the hash")
	}
}

func TestWriteThenReadIsStable(t *testing.T) {
	artifact := pngFile(t, 9)
	var asked []string
	picture := func(src string) ([]byte, string, error) {
		asked = append(asked, src)
		return artifact, "image/png", nil
	}
	doc := welcomeDoc(t, "artifact:hero123")
	logo := findBlock(doc.Blocks, "logo")
	logo.Src = testPNG(t, 5, false)

	fileJSON, pictures, hash, err := WritePackageTemplate("welcome-1", "Welcome", "", doc, picture)
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != "artifact:hero123" {
		t.Fatalf("the callback should be asked for the artifact only: %v", asked)
	}
	if len(pictures) != 2 || bytes.Contains(fileJSON, []byte("data:image")) || bytes.Contains(fileJSON, []byte("artifact:")) {
		t.Fatalf("pictures = %d, file = %.300s", len(pictures), fileJSON)
	}
	name := regexp.MustCompile(`^templates/welcome-1/(logo|hero)-[0-9a-f]{8}\.png$`)
	for _, p := range pictures {
		if !name.MatchString(p.Path) {
			t.Errorf("picture path %q", p.Path)
		}
		if !bytes.Contains(fileJSON, []byte(`"file:`+p.Path+`"`)) {
			t.Errorf("file does not reference %s", p.Path)
		}
	}

	kit := testKit(t)
	kitJSON, kitPictures, kitHash, err := WritePackageKit(kit)
	if err != nil {
		t.Fatal(err)
	}
	if len(kitPictures) != 4 || bytes.Contains(kitJSON, []byte("data:image")) {
		t.Fatalf("kit pictures = %d", len(kitPictures))
	}
	for _, p := range kitPictures {
		if !strings.HasPrefix(p.Path, "brand/") {
			t.Errorf("kit picture path %q", p.Path)
		}
	}

	tree := fstest.MapFS{
		"templates/welcome-1.email.json": {Data: fileJSON},
		"brand.json":                     {Data: kitJSON},
	}
	for _, p := range append(pictures, kitPictures...) {
		tree[p.Path] = &fstest.MapFile{Data: p.Bytes}
	}
	templates, gotKit, problems, err := ReadPackageEmail(tree)
	if err != nil || len(problems) != 0 {
		t.Fatalf("%v %+v", err, problems)
	}
	if len(templates) != 1 || templates[0].Hash != hash || templates[0].Name != "Welcome" {
		t.Fatalf("template hash %v vs %s", templates, hash)
	}
	want := doc
	findBlock(want.Blocks, "hero").Src = "data:image/png;base64," + base64.StdEncoding.EncodeToString(artifact)
	wantJSON, _ := want.JSON()
	gotJSON, _ := templates[0].Document.JSON()
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatal("the document read back differs from the one written")
	}
	wantKit, _ := kit.JSON()
	if gotKit == nil || gotKit.Hash != kitHash || !bytes.Equal(gotKit.JSON, wantKit) {
		t.Fatal("the kit read back differs from the one written")
	}

	// Writing is deterministic.
	again, _, againHash, _ := WritePackageTemplate("welcome-1", "Welcome", "", doc, picture)
	if !bytes.Equal(again, fileJSON) || againHash != hash {
		t.Fatal("writing twice differs")
	}
}

// withPurposeKey is a template file with a top-level "purpose" added, written
// as a person might write it, in any order: the reader canonicalizes.
func withPurposeKey(t *testing.T, file []byte, purpose any) []byte {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(file, &fields); err != nil {
		t.Fatal(err)
	}
	fields["purpose"] = purpose
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestReadPackageEmailReadsAPurpose: a template file may name its purpose,
// marketing or transactional. It is read into Purpose and is part of the
// canonical file and of its hash, right after the name, so a file whose only
// change is its purpose is a change. A file that names none reads exactly as it
// did before a file could name one: no Purpose, the same bytes, the same hash.
func TestReadPackageEmailReadsAPurpose(t *testing.T) {
	doc := customDoc("Your order")
	plain := templateFile(t, doc, "Order")
	read := func(data []byte) (PackageTemplate, []PackageProblem) {
		t.Helper()
		templates, _, problems, err := ReadPackageEmail(fstest.MapFS{"templates/order.email.json": {Data: data}})
		if err != nil {
			t.Fatal(err)
		}
		if len(templates) != 1 {
			return PackageTemplate{}, problems
		}
		return templates[0], problems
	}

	none, problems := read(plain)
	canonical, err := doc.JSON()
	if err != nil {
		t.Fatal(err)
	}
	before := withName("Order", canonical)
	if len(problems) != 0 || none.Purpose != "" || !bytes.Equal(none.JSON, before) || none.Hash != hashOf(before) {
		t.Fatalf("a file that names no purpose read as purpose %q, problems %+v, JSON %.80s", none.Purpose, problems, none.JSON)
	}

	hashes := map[string]string{none.Hash: ""}
	for _, purpose := range []string{PurposeMarketing, PurposeTransactional} {
		got, problems := read(withPurposeKey(t, plain, purpose))
		if len(problems) != 0 || got.Purpose != purpose {
			t.Fatalf("%s: purpose %q, problems %+v", purpose, got.Purpose, problems)
		}
		if head := "{\n  \"name\": \"Order\",\n  \"purpose\": \"" + purpose + "\",\n"; !bytes.HasPrefix(got.JSON, []byte(head)) {
			t.Fatalf("%s: the canonical file begins %.80q", purpose, got.JSON)
		}
		if got.Hash != hashOf(got.JSON) {
			t.Fatalf("%s: the hash is not the canonical file's", purpose)
		}
		if _, seen := hashes[got.Hash]; seen {
			t.Fatalf("%s: the purpose is not part of the hash", purpose)
		}
		hashes[got.Hash] = purpose
	}
}

// TestReadPackageEmailRefusesAnUnknownPurpose: a "purpose" that is not one of
// the two leaves the file out, with the sentence that says which they are.
func TestReadPackageEmailRefusesAnUnknownPurpose(t *testing.T) {
	plain := templateFile(t, customDoc("S"), "N")
	for _, bad := range []any{"Marketing", "newsletter", "", " transactional", 3, nil, []any{"marketing"}} {
		templates, _, problems, err := ReadPackageEmail(fstest.MapFS{"templates/x.email.json": {Data: withPurposeKey(t, plain, bad)}})
		if err != nil {
			t.Fatal(err)
		}
		p := problemFor(problems, "templates/x.email.json")
		if len(templates) != 0 || p == nil || p.Message != `The "purpose" must be "marketing" or "transactional".` {
			t.Errorf("purpose %#v: templates %d, problem %+v", bad, len(templates), p)
		}
	}
}

// TestWritePackageTemplateWritesThePurpose: a purpose is written right after
// the name and reads back as it was written, with the hash the read computes.
// None writes the file exactly as it was written before a file could name one,
// and an unknown purpose is refused.
func TestWritePackageTemplateWritesThePurpose(t *testing.T) {
	doc := customDoc("Your order")
	for _, purpose := range []string{"", PurposeMarketing, PurposeTransactional} {
		fileJSON, _, hash, err := WritePackageTemplate("order", "Order", purpose, doc, nil)
		if err != nil {
			t.Fatalf("%q: %v", purpose, err)
		}
		templates, _, problems, err := ReadPackageEmail(fstest.MapFS{"templates/order.email.json": {Data: fileJSON}})
		if err != nil || len(problems) != 0 || len(templates) != 1 {
			t.Fatalf("%q: %v %+v", purpose, err, problems)
		}
		if templates[0].Purpose != purpose || templates[0].Hash != hash {
			t.Fatalf("%q: read back as purpose %q, hash %s, want %s", purpose, templates[0].Purpose, templates[0].Hash, hash)
		}
		if purpose == "" && !bytes.Equal(fileJSON, templateFile(t, doc, "Order")) {
			t.Fatalf("no purpose must write the file as before:\n%s", fileJSON)
		}
		if purpose != "" && !bytes.HasPrefix(fileJSON, []byte("{\n  \"name\": \"Order\",\n  \"purpose\": \""+purpose+"\",\n")) {
			t.Fatalf("%q: the file begins %.80q", purpose, fileJSON)
		}
	}
	if _, _, _, err := WritePackageTemplate("order", "Order", "newsletter", doc, nil); err == nil {
		t.Fatal("an unknown purpose must be refused")
	}
}

func TestWritePackageTemplateRefusals(t *testing.T) {
	doc := welcomeDoc(t, "artifact:a")
	none := func(string) ([]byte, string, error) { return nil, "", fmt.Errorf("not yours") }
	for _, c := range []struct {
		name, slug, tname string
		fn                func(string) ([]byte, string, error)
	}{
		{"bad slug", "Bad Slug", "N", none},
		{"empty name", "ok", "", none},
		{"unreadable picture", "ok", "N", none},
		{"no callback", "ok", "N", nil},
	} {
		if _, _, _, err := WritePackageTemplate(c.slug, c.tname, "", doc, c.fn); err == nil {
			t.Errorf("%s: expected an error", c.name)
		}
	}
}

func TestReadPackageEmailFixtureTree(t *testing.T) {
	templates, kit, problems, err := ReadPackageEmail(mustSub(t, "testdata/package"))
	if err != nil || len(problems) != 0 {
		t.Fatalf("%v %+v", err, problems)
	}
	if len(templates) != 2 || kit == nil {
		t.Fatalf("templates = %d, kit = %v", len(templates), kit != nil)
	}
}

func mustSub(t *testing.T, dir string) fs.FS {
	t.Helper()
	return os.DirFS(dir)
}

// A bad picture reference is one problem for its file; the rest is still read,
// on a fake tree and on a real directory.
func TestReadPackageEmailBadReferencesDoNotAbort(t *testing.T) {
	png := pngFile(t, 4)
	refs := []string{"file:templates/a\x00b.png", "file:templates/bad.email.json/a.png", "file:templates/" + strings.Repeat("n", 5000) + ".png", "file:templates/x/\x01.png"}
	dir := t.TempDir()
	mapTree := fstest.MapFS{"templates/good.email.json": {Data: templateFile(t, customDoc("S"), "Good")}}
	write := func(p string, data []byte) {
		full := dir + "/" + p
		if err := os.MkdirAll(full[:strings.LastIndex(full, "/")], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("templates/good.email.json", templateFile(t, customDoc("S"), "Good"))
	for i, ref := range refs {
		p := fmt.Sprintf("templates/bad%d.email.json", i)
		data := templateFile(t, welcomeDoc(t, ref), "Bad")
		mapTree[p] = &fstest.MapFile{Data: data}
		write(p, data)
	}
	_ = png
	for name, tree := range map[string]fs.FS{"map": mapTree, "dir": os.DirFS(dir)} {
		templates, _, problems, err := ReadPackageEmail(tree)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(templates) != 1 || templates[0].Slug != "good" || len(problems) != len(refs) {
			t.Errorf("%s: templates %d, problems %+v", name, len(templates), problems)
		}
	}
}

func TestReadPackageEmailBoundsRepeatedReferences(t *testing.T) {
	doc := welcomeDoc(t, "file:templates/x/p.png")
	for i := 0; i < 5000; i++ {
		b := *findBlock(doc.Blocks, "hero")
		b.ID = fmt.Sprintf("r%d", i)
		doc.Blocks = append(doc.Blocks, b)
	}
	tree := fstest.MapFS{
		"templates/x.email.json":  {Data: templateFile(t, doc, "X")},
		"templates/x/p.png":       {Data: padded(t, 4, 300000, 0)},
		"templates/ok.email.json": {Data: templateFile(t, customDoc("S"), "Ok")},
	}
	start := time.Now()
	templates, _, problems, err := ReadPackageEmail(tree)
	if err != nil || len(templates) != 1 || len(problems) != 1 || problems[0].Path != "templates/x.email.json" {
		t.Fatalf("%v %d %+v", err, len(templates), problems)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %s", took)
	}
	// A few references to a large picture stop on the running total.
	doc = welcomeDoc(t, "file:templates/x/p.png")
	for i := 0; i < 10; i++ {
		b := *findBlock(doc.Blocks, "hero")
		b.ID = fmt.Sprintf("r%d", i)
		doc.Blocks = append(doc.Blocks, b)
	}
	tree["templates/x.email.json"] = &fstest.MapFile{Data: templateFile(t, doc, "X")}
	tree["templates/x/p.png"] = &fstest.MapFile{Data: padded(t, 4, 700000, 0)}
	_, _, problems, _ = ReadPackageEmail(tree)
	if len(problems) != 1 || !strings.Contains(problems[0].Message, "2 MiB") {
		t.Fatalf("%+v", problems)
	}
}

func TestReadPackageEmailRefusesLinkedDirectoriesAndFiles(t *testing.T) {
	png := pngFile(t, 4)
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(root+"/real/pics", 0o755))
	must(os.WriteFile(root+"/real/pics/a.png", png, 0o644))
	must(os.MkdirAll(root+"/email/templates", 0o755))
	must(os.Symlink(root+"/real/pics", root+"/email/linked"))
	must(os.Symlink(root+"/real/pics/a.png", root+"/email/file.png"))
	must(os.WriteFile(root+"/email/templates/dir.email.json", templateFile(t, welcomeDoc(t, "file:linked/a.png"), "D"), 0o644))
	must(os.WriteFile(root+"/email/templates/file.email.json", templateFile(t, welcomeDoc(t, "file:file.png"), "F"), 0o644))
	must(os.WriteFile(root+"/email/real.png", png, 0o644))
	must(os.WriteFile(root+"/email/templates/real.email.json", templateFile(t, welcomeDoc(t, "file:real.png"), "R"), 0o644))
	// A linked template file is refused too.
	must(os.Symlink(root+"/email/templates/real.email.json", root+"/email/templates/ln.email.json"))
	templates, _, problems, err := ReadPackageEmail(os.DirFS(root + "/email"))
	if err != nil {
		t.Fatal(err)
	}
	if len(templates) != 1 || templates[0].Slug != "real" || len(problems) != 3 {
		t.Fatalf("templates %d, problems %+v", len(templates), problems)
	}
}

func TestReadPackageEmailCapsProblems(t *testing.T) {
	tree := fstest.MapFS{}
	for i := 0; i < 120; i++ {
		tree[fmt.Sprintf("templates/b%03d.email.json", i)] = &fstest.MapFile{Data: []byte("{")}
	}
	_, _, problems, err := ReadPackageEmail(tree)
	if err != nil || len(problems) != 51 || problems[50].Message != "and 70 more files were skipped" {
		t.Fatalf("%v %d %+v", err, len(problems), problems[len(problems)-1])
	}
}

func TestReadPackageEmailKitTotals(t *testing.T) {
	// Many references to one large picture across a kit's slots stop early.
	k := testKit(t)
	k.Logo.Src, k.Logo.OnColour, k.Logo.Wide = "file:brand/big.png", "file:brand/big.png", "file:brand/big.png"
	k.Signature = &BrandSignature{Photo: "file:brand/big.png", Picture: "file:brand/big.png"}
	k.Social = nil
	data, _ := k.JSON()
	tree := fstest.MapFS{"brand.json": {Data: data}, "brand/big.png": {Data: padded(t, 4, 400000, 0)}}
	kit, _, problems, _ := func() (any, any, []PackageProblem, error) {
		_, kit, problems, err := ReadPackageEmail(tree)
		return kit, nil, problems, err
	}()
	if len(problems) != 1 || problems[0].Path != "brand.json" {
		t.Fatalf("%v %+v", kit, problems)
	}
}
