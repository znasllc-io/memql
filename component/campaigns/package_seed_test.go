package campaigns

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// package_seed_test.go -- what the package seed decides without a database:
// the id a file's template is given, the order its rules are taken in, and the
// arguments it refuses or reports before it reads or writes anything. Every
// rule against stored rows (create, unchanged, archived, writing, update,
// waiting, Use, Dismiss, the carry-forward and the conflict) runs on the DB
// lane, in package_seed_db_test.go.

// TestPackageTemplateIDIsMadeFromTheFile: a file's template id is the
// organization, the package and the path, hashed the way a Library file's is,
// and it is an id campaignSaveTemplate accepts.
func TestPackageTemplateIDIsMadeFromTheFile(t *testing.T) {
	sum := sha256.Sum256([]byte("memql/campaigns/template-package\x00acme\x00acme-site\x00templates/welcome.email.json"))
	id := packageTemplateID("acme", "acme-site", "templates/welcome.email.json")
	if want := hex.EncodeToString(sum[:])[:32]; id != want {
		t.Fatalf("packageTemplateID = %s, want %s", id, want)
	}
	if !templateIDPattern.MatchString(id) {
		t.Fatalf("%s is not an id a save accepts", id)
	}
	for _, other := range []string{
		packageTemplateID("other", "acme-site", "templates/welcome.email.json"),
		packageTemplateID("acme", "other-site", "templates/welcome.email.json"),
		packageTemplateID("acme", "acme-site", "templates/thanks.email.json"),
		sourceTemplateID("acme", "templates/welcome.email.json"),
	} {
		if other == id {
			t.Errorf("another file, package or organization shares the id %s", id)
		}
	}
}

// TestSeedRulesAreTakenInOrder: one outcome per file, decided by the first
// rule that holds: no row, unchanged, archived, writing, an untouched draft,
// and otherwise waiting. The kit has no status and no composition.
func TestSeedRulesAreTakenInOrder(t *testing.T) {
	const synced, later = "2030-01-01T00:00:00Z", "2030-01-02T00:00:00.000001Z"
	file, older, other := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	row := func(status, revision string, more map[string]any) map[string]any {
		r := map[string]any{
			"id": "v1:campaigns:template:t1", "status": status, "createdAt": revision,
			"packageSource": map[string]any{"package": "acme-site", "path": "templates/welcome.email.json", "contentHash": older, "syncedRevision": synced},
		}
		for k, v := range more {
			r[k] = v
		}
		return r
	}
	writing := map[string]any{"composition": map[string]any{"state": compositionWriting, "goalId": "g1"}}
	syncedFile := map[string]any{"packageSource": map[string]any{"package": "acme-site", "path": "templates/welcome.email.json", "contentHash": file, "syncedRevision": synced}}
	waits := func(hash string) map[string]any {
		return map[string]any{"pendingVersion": map[string]any{"name": "Welcome", "document": map[string]any{}, "contentHash": hash, "at": later}}
	}
	both := func(a, b map[string]any) map[string]any {
		out := map[string]any{}
		for _, m := range []map[string]any{a, b} {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		row  map[string]any
		want string
	}{
		{"no template yet", nil, seedCreated},
		{"the file last synced", row("draft", later, syncedFile), seedUnchanged},
		{"the file already waiting", row("ready", later, waits(file)), seedUnchanged},
		{"an archived template, its file unchanged", row("archived", later, syncedFile), seedUnchanged},
		{"MemQL writing, the file unchanged", row("draft", synced, both(syncedFile, writing)), seedUnchanged},
		{"an archived template, a new file", row("archived", synced, nil), seedArchived},
		{"an archived template MemQL is writing", row("archived", synced, writing), seedArchived},
		{"MemQL writing an untouched draft", row("draft", synced, writing), seedWriting},
		{"an untouched draft", row("draft", synced, nil), seedUpdated},
		{"an untouched draft with an older version waiting", row("draft", synced, waits(other)), seedUpdated},
		{"an edited draft", row("draft", later, nil), seedWaiting},
		{"a ready template, untouched", row("ready", synced, nil), seedWaiting},
		{"a ready template, edited", row("ready", later, waits(other)), seedWaiting},
		{"a template with no sync record", map[string]any{"status": "draft", "createdAt": synced}, seedWaiting},
		{"a waiting version that was cleared", row("draft", later, map[string]any{"pendingVersion": map[string]any{}}), seedWaiting},
	} {
		if got := seedRule(c.row, file); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}

	kit := func(revision string, more map[string]any) map[string]any {
		r := map[string]any{"createdAt": revision, "kit": map[string]any{}, "packageSource": map[string]any{"package": "acme-site", "path": "brand.json", "contentHash": older, "syncedRevision": synced}}
		for k, v := range more {
			r[k] = v
		}
		return r
	}
	for _, c := range []struct {
		name string
		row  map[string]any
		want string
	}{
		{"no kit yet", nil, seedCreated},
		{"the file last synced", kit(later, map[string]any{"packageSource": map[string]any{"contentHash": file, "syncedRevision": synced}}), seedUnchanged},
		{"the file already waiting", kit(later, map[string]any{"pendingVersion": map[string]any{"contentHash": file, "kit": map[string]any{}}}), seedUnchanged},
		{"a kit nobody saved since the sync", kit(synced, nil), seedUpdated},
		{"a kit a person saved", kit(later, nil), seedWaiting},
		{"a kit a person made", map[string]any{"createdAt": synced, "kit": map[string]any{}}, seedWaiting},
	} {
		if got := kitSeedRule(c.row, file); got != c.want {
			t.Errorf("kit, %s: %s, want %s", c.name, got, c.want)
		}
	}
}

// TestSeedRefusesItsArgumentsBeforeReading: what the deploy must always send
// (the organization, the package, the list of files) is checked before the
// seed reads anything, and a call missing one is refused as a whole.
func TestSeedRefusesItsArgumentsBeforeReading(t *testing.T) {
	ctx := auth.ContextWithInternalOrigin(importCtx())
	good := func() map[string]any {
		return map[string]any{"accountId": templateOrg, "package": "acme-site", "templates": []any{}}
	}
	for _, c := range []struct {
		name   string
		change func(map[string]any)
		ctx    context.Context
	}{
		{"no organization", func(a map[string]any) { delete(a, "accountId") }, ctx},
		{"no package", func(a map[string]any) { a["package"] = "  " }, ctx},
		{"a package name on two lines", func(a map[string]any) { a["package"] = "acme\nsite" }, ctx},
		{"no list of files", func(a map[string]any) { delete(a, "templates") }, ctx},
		{"files that are not a list", func(a map[string]any) { a["templates"] = "templates/welcome.email.json" }, ctx},
		{"a kit that is not an object", func(a map[string]any) { a["brandKit"] = "brand.json" }, ctx},
		{"too many files", func(a map[string]any) {
			files := make([]any, 201)
			for i := range files {
				files[i] = map[string]any{}
			}
			a["templates"] = files
		}, ctx},
		{"nobody signed in", func(map[string]any) {}, auth.ContextWithInternalOrigin(context.Background())},
	} {
		engine := &originEngine{}
		w := newTestWorker(t, engine, &recordingSender{})
		w.templateGate, w.brandGate = (&layoutGateLog{}).acquire, (&layoutGateLog{}).acquire
		args := good()
		c.change(args)
		if _, err := w.handleSeedPackageEmail(c.ctx, args, 0); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
		if len(engine.calls) != 0 {
			t.Errorf("%s: the seed read %d times before refusing", c.name, len(engine.calls))
		}
	}
}

// TestSeedReportsAFileItCannotUse: a file the seed cannot use is one line that
// says why, and the other files are seeded. The kit's line (brand.json) comes
// first, then the templates' in path order; a path listed twice is seeded once.
func TestSeedReportsAFileItCannotUse(t *testing.T) {
	tw := newTemplateWorld(t)
	tw.w.brandGate = (&layoutGateLog{}).acquire
	hash := strings.Repeat("a", 64)
	file := func(path, name string, document any, contentHash string) map[string]any {
		return map[string]any{"path": path, "name": name, "document": document, "contentHash": contentHash}
	}
	unreadable := readyConfirmation(tw.t)
	unreadable["blocks"] = "not a list of blocks"
	badPurpose := file("templates/bad-purpose.email.json", "Bad purpose", readyConfirmation(t), hash)
	badPurpose["purpose"] = "newsletter"
	args := map[string]any{"accountId": templateOrg, "package": "acme-site", "templates": []any{
		file("templates/welcome.email.json", "Welcome", readyConfirmation(t), hash),
		file("templates/welcome.email.json", "Welcome again", readyConfirmation(t), hash),
		file("../escape.email.json", "Escape", readyConfirmation(t), hash),
		file("templates/Bad Name.email.json", "Bad", readyConfirmation(t), hash),
		file("templates/no-hash.email.json", "No hash", readyConfirmation(t), "not-a-hash"),
		file("templates/no-name.email.json", " ", readyConfirmation(t), hash),
		file("templates/two-lines.email.json", "Two\nlines", readyConfirmation(t), hash),
		file("templates/broken.email.json", "Broken", unreadable, hash),
		file("templates/nothing.email.json", "Nothing", nil, hash),
		badPurpose,
	}, "brandKit": map[string]any{"kit": map[string]any{"theme": "not a theme"}, "contentHash": hash}}
	nodes, err := tw.w.handleSeedPackageEmail(auth.ContextWithInternalOrigin(importCtx()), args, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].ID != "campaignPackageEmailSeeded" {
		t.Fatalf("the answer: %+v", nodes)
	}
	var answer struct {
		Results []struct{ Path, Outcome, Message string } `json:"results"`
	}
	if err := json.Unmarshal(nodes[0].Payload, &answer); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range answer.Results {
		got = append(got, r.Path+" "+r.Outcome)
		if r.Outcome == seedFailed && strings.TrimSpace(r.Message) == "" {
			t.Errorf("%s failed without saying why", r.Path)
		}
		if r.Path == "templates/bad-purpose.email.json" && r.Message != errSeedPurpose.Error() {
			t.Errorf("a file with an unknown purpose says %q", r.Message)
		}
	}
	want := []string{
		"brand.json failed",
		"../escape.email.json failed",
		"templates/Bad Name.email.json failed",
		"templates/bad-purpose.email.json failed",
		"templates/broken.email.json failed",
		"templates/no-hash.email.json failed",
		"templates/no-name.email.json failed",
		"templates/nothing.email.json failed",
		"templates/two-lines.email.json failed",
		"templates/welcome.email.json created",
		"templates/welcome.email.json failed",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines %v\nwant  %v\n(%+v)", got, want, answer.Results)
	}
	if writes := tw.engine.writes(); len(writes) != 1 || !strings.HasPrefix(writes[0].query, "mutation createTemplate(") || !writes[0].internal {
		t.Fatalf("writes: %+v", writes)
	}
}

// TestSeedNamesAPurposeOnlyWhenTheFileDoes: the template a file creates takes
// the purpose the file names, and a file that names none creates a template as
// a file did before one could: with no purpose at all, which reads as
// marketing.
func TestSeedNamesAPurposeOnlyWhenTheFileDoes(t *testing.T) {
	hash := strings.Repeat("b", 64)
	for _, purpose := range []string{"", purposeMarketing, purposeTransactional} {
		tw := newTemplateWorld(t)
		tw.w.brandGate = (&layoutGateLog{}).acquire
		file := map[string]any{"path": "templates/welcome.email.json", "name": "Welcome", "document": readyConfirmation(t), "contentHash": hash}
		if purpose != "" {
			file["purpose"] = purpose
		}
		args := map[string]any{"accountId": templateOrg, "package": "acme-site", "templates": []any{file}}
		if _, err := tw.w.handleSeedPackageEmail(auth.ContextWithInternalOrigin(importCtx()), args, 0); err != nil {
			t.Fatalf("%q: %v", purpose, err)
		}
		writes := tw.engine.writes()
		if len(writes) != 1 || !strings.HasPrefix(writes[0].query, "mutation createTemplate(") {
			t.Fatalf("%q: writes %+v", purpose, writes)
		}
		named := strings.Contains(writes[0].query, "purpose:")
		if purpose == "" && named {
			t.Errorf("a file that names no purpose created a template with one: %s", writes[0].query)
		}
		if purpose != "" && !strings.Contains(writes[0].query, `purpose: "`+purpose+`"`) {
			t.Errorf("a file whose purpose is %s created %s", purpose, writes[0].query)
		}
	}
}
