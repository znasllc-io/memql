package packages

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/znasllc-io/memql/component/compose/emaildoc"
	"github.com/znasllc-io/memql/component/edge"
)

// email_seed_test.go -- the seeding_email stage (email as code, section 3 of
// docs/superpowers/specs/2026-11-05-email-as-code-design.md) on the offline
// harness: where it sits in the D6 order, what it sends and as whom, the line
// it records for each file, that it never fails a deploy, the runs it leaves
// alone, and that a package with no email/ folder deploys exactly as it did
// before the stage existed.

const seedStatement = "builtin campaignSeedPackageEmail"

// orgPackage is ownerPackage tied to its organization, which is where its
// emails are seeded.
func orgPackage() map[string]any {
	pkg := ownerPackage()
	pkg["accountId"] = "v1:accounts:account:acme-org"
	return pkg
}

// spaOnlyEmailPackage is emailPackage with no DSL, so a run needs no
// authoring authority and has no stage or roll.
func spaOnlyEmailPackage(t *testing.T) fstest.MapFS {
	t.Helper()
	p := emailPackage(t)
	delete(p, "dsl/acme/concepts.memql")
	delete(p, "dsl/acme/memql.toml")
	return p
}

// packageEmailOf is the package's email files as the stage reads them.
func packageEmailOf(t *testing.T, tree fs.FS) ([]emaildoc.PackageTemplate, *emaildoc.PackageKit) {
	t.Helper()
	sub, err := fs.Sub(tree, EmailRoot)
	if err != nil {
		t.Fatal(err)
	}
	templates, kit, problems, err := emaildoc.ReadPackageEmail(sub)
	if err != nil || len(problems) > 0 || kit == nil {
		t.Fatalf("the fixture's emails: %v %+v", err, problems)
	}
	return templates, kit
}

func seedLine(path, outcome, message string) map[string]any {
	return map[string]any{"path": path, "outcome": outcome, "message": message}
}

// seedAnswer is campaignSeedPackageEmail's one row.
func seedAnswer(lines ...map[string]any) []map[string]any {
	results := make([]any, 0, len(lines))
	for _, l := range lines {
		results = append(results, l)
	}
	return []map[string]any{{"results": results}}
}

func confirmedDeploy(t *testing.T, h *harness, actor Actor) *DeployOutcome {
	t.Helper()
	out, err := Deploy(context.Background(), h.deps, DeployRequest{
		PackageId:  "v1:platform:package:abc",
		Actor:      actor,
		Confirmed:  true,
		Placements: firstDeployPlacements(),
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	return out
}

// advances is the statuses the row was advanced through, in order.
func advances(h *harness) []string {
	var order []string
	for _, q := range h.engine.statements() {
		if strings.HasPrefix(q, "mutation advancePackageDeployment") {
			order = append(order, strings.Trim(strings.SplitN(strings.Split(q, "status: ")[1], ")", 2)[0], `" `))
		}
	}
	return order
}

func countStatements(h *harness, sub string) int {
	n := 0
	for _, q := range h.engine.statements() {
		if strings.Contains(q, sub) {
			n++
		}
	}
	return n
}

// TestSeedStageRunsAfterTheRoll: the emails are seeded after the DSL rolled and
// before any site is placed, by the one campaigns builtin, with internal origin
// for the package's organization and name, every file with its hash.
func TestSeedStageRunsAfterTheRoll(t *testing.T) {
	tree := emailPackage(t)
	templates, kit := packageEmailOf(t, tree)
	h := newHarness(t, tree, orgPackage())
	h.engine.rows[seedStatement] = seedAnswer(
		seedLine("brand.json", "created", "created the brand kit"),
		seedLine("templates/thanks.email.json", "created", "created as a draft"),
		seedLine("templates/welcome.email.json", "created", "created as a draft"),
	)
	out := confirmedDeploy(t, h, mayDeployDsl())
	if out.Status != StatusSucceeded {
		t.Fatalf("status %s", out.Status)
	}
	if got, want := strings.Join(advances(h), " "), "building staging_dsl rolling seeding_email publishing"; got != want {
		t.Fatalf("the stages were %s, want %s", got, want)
	}
	stmts := h.engine.statements()
	seed := statementIndex(stmts, seedStatement)
	if roll, publish := statementIndex(stmts, `status: "rolling"`), statementIndex(stmts, `status: "publishing"`); seed < 0 || !(roll < seed && seed < publish) {
		t.Fatalf("the seed ran at %d, the roll at %d and the publish at %d", seed, roll, publish)
	}
	call := stmts[seed]
	for _, want := range []string{`accountId: "v1:accounts:account:acme-org"`, `package: "acme"`, kit.Hash} {
		if !strings.Contains(call, want) {
			t.Errorf("the seed call does not carry %s", want)
		}
	}
	for _, tpl := range templates {
		if !strings.Contains(call, tpl.Path) || !strings.Contains(call, tpl.Hash) {
			t.Errorf("the seed call does not carry %s with its hash", tpl.Path)
		}
	}
	if who, _ := h.engine.ranAsFor(seedStatement); !who.internal {
		t.Error("the seed ran without internal origin, which the builtin refuses")
	}
	if len(h.publisher.published) != 2 {
		t.Fatalf("both apps must still be placed: %v", h.publisher.published)
	}
}

// TestSeedStageSkipsWhenNothingChanged: a file whose hash the organization
// already holds, as the file last synced or as the version waiting, is not
// sent: a deploy that changed no email does not enter the stage, and says
// every file is unchanged.
func TestSeedStageSkipsWhenNothingChanged(t *testing.T) {
	tree := spaOnlyEmailPackage(t)
	templates, kit := packageEmailOf(t, tree)
	h := newHarness(t, tree, orgPackage())
	h.engine.rows[`path: "`+templates[0].Path+`"`] = []map[string]any{{"packageSource": map[string]any{"package": "acme", "path": templates[0].Path, "contentHash": templates[0].Hash}}}
	h.engine.rows[`path: "`+templates[1].Path+`"`] = []map[string]any{{"packageSource": map[string]any{"package": "acme", "path": templates[1].Path, "contentHash": strings.Repeat("0", 64)}, "pendingVersion": map[string]any{"contentHash": templates[1].Hash}}}
	h.engine.rows["query brandKitForAccount"] = []map[string]any{{"packageSource": map[string]any{"package": "acme", "path": "brand.json", "contentHash": kit.Hash}}}
	out := confirmedDeploy(t, h, plainUser())
	if countStatements(h, seedStatement) != 0 || strings.Contains(strings.Join(advances(h), " "), StatusSeedingEmail) {
		t.Fatalf("nothing changed and the stage ran: %v", advances(h))
	}
	email := out.Report.Email
	if email == nil || !email.Synced || email.Unchanged != 3 || len(email.Seeded) != 0 {
		t.Fatalf("the report says %+v, want three files unchanged", email)
	}
	if out.Status != StatusSucceeded || len(h.publisher.published) != 2 {
		t.Fatalf("the deploy: %s %v", out.Status, h.publisher.published)
	}
}

// TestSeedStageNotesEachFile: the builtin's line for each file it was sent is
// the run's, on its report, in the seed's order, beside the count of files that
// did not change; the report is recorded again once the stage has run.
func TestSeedStageNotesEachFile(t *testing.T) {
	tree := spaOnlyEmailPackage(t)
	templates, _ := packageEmailOf(t, tree)
	h := newHarness(t, tree, orgPackage())
	h.engine.rows[`path: "`+templates[0].Path+`"`] = []map[string]any{{"packageSource": map[string]any{"package": "acme", "path": templates[0].Path, "contentHash": templates[0].Hash}}}
	h.engine.rows[seedStatement] = seedAnswer(
		seedLine("brand.json", "waiting", "a newer version is waiting for a person to use or dismiss it"),
		seedLine(templates[1].Path, "failed", "this file's template id is used by a template you can't open"),
	)
	out := confirmedDeploy(t, h, plainUser())
	email := out.Report.Email
	if email == nil || email.Unchanged != 1 || len(email.Seeded) != 2 {
		t.Fatalf("the report says %+v", email)
	}
	if l := email.Seeded[0]; l.Path != "brand.json" || l.Outcome != "waiting" {
		t.Errorf("the first line is %+v", l)
	}
	if l := email.Seeded[1]; l.Path != templates[1].Path || l.Outcome != "failed" || !strings.Contains(l.Message, "can't open") {
		t.Errorf("the second line is %+v", l)
	}
	if call := h.engine.statements()[statementIndex(h.engine.statements(), seedStatement)]; strings.Contains(call, templates[0].Hash) {
		t.Error("an unchanged file was sent to the seed")
	}
	if n := countStatements(h, "mutation recordPackageDeploymentReport"); n != 2 {
		t.Errorf("the report was recorded %d times, want once at analysis and once after the seed", n)
	}
	if out.Status != StatusSucceeded {
		t.Fatalf("status %s", out.Status)
	}
}

// TestSeedStageNeverFailsTheDeploy: a seed the engine refuses is a line for
// every file it was to sync, with the sentence, and the deploy goes on to place
// every site: a broken email never stops a storefront fix, and nothing is
// rolled back.
func TestSeedStageNeverFailsTheDeploy(t *testing.T) {
	tree := emailPackage(t)
	h := newHarness(t, tree, orgPackage())
	h.engine.fail = map[string]error{seedStatement: errors.New("template write permission is required in this organization")}
	out := confirmedDeploy(t, h, mayDeployDsl())
	if out.Status != StatusSucceeded || len(h.publisher.published) != 2 {
		t.Fatalf("a refused seed failed the deploy: %s %v", out.Status, h.publisher.published)
	}
	email := out.Report.Email
	if email == nil || len(email.Seeded) != 3 {
		t.Fatalf("the report says %+v, want a line for each file", email)
	}
	for _, l := range email.Seeded {
		if l.Outcome != "failed" || !strings.Contains(l.Message, "template write permission is required") {
			t.Errorf("line %+v", l)
		}
	}
	if h.roller.rolls != 1 {
		t.Fatalf("the roll must stand: %d", h.roller.rolls)
	}
}

// TestSeedStageWithoutOrganizationNotes: a package that belongs to no
// organization has nowhere to seed its emails; the run says so, reads nothing
// and deploys the rest.
func TestSeedStageWithoutOrganizationNotes(t *testing.T) {
	h := newHarness(t, spaOnlyEmailPackage(t), ownerPackage())
	out := confirmedDeploy(t, h, plainUser())
	if countStatements(h, seedStatement)+countStatements(h, "templateForPackage")+countStatements(h, "brandKitForAccount") != 0 {
		t.Fatal("a package with no organization read or seeded emails")
	}
	if email := out.Report.Email; email == nil || !strings.Contains(email.Note, "organization") || email.Synced {
		t.Fatalf("the report says %+v, want a note about the organization", email)
	}
	if out.Status != StatusSucceeded || len(h.publisher.published) != 2 {
		t.Fatalf("the deploy: %s %v", out.Status, h.publisher.published)
	}
}

// TestAutoDeploySeedsAsThePackageOwner: an automatic run has nobody at the
// keyboard, and seeds as the package's owner, whose identity it borrows, with
// internal origin; the engine judges the organization by the owner's own role.
func TestAutoDeploySeedsAsThePackageOwner(t *testing.T) {
	tree := spaOnlyEmailPackage(t)
	pkg := orgPackage()
	pkg["autoDeploy"] = true
	h := newHarness(t, tree, pkg)
	rep, err := Analyze(tree, Options{SourceVersion: "sha-old"})
	if err != nil {
		t.Fatal(err)
	}
	h.engine.rows["query packageDeployments"] = []map[string]any{{
		"id": "v1:platform:packageDeployment:earlier", "packageId": "v1:platform:package:abc", "status": StatusSucceeded, "report": reportMap(t, rep),
	}}
	h.engine.rows["query sitesForPackage"] = []map[string]any{
		{"id": "v1:platform:site:storefront", "hostname": "shop.example.com", "packageDeployableName": "storefront"},
		{"id": "v1:platform:site:docs", "hostname": "docs.example.com", "packageDeployableName": "docs"},
	}
	h.engine.rows[seedStatement] = seedAnswer(seedLine("brand.json", "updated", "updated the brand kit"))
	started, err := h.deps.startAutoRun(context.Background(), pkg, "sha-new")
	if err != nil || !started {
		t.Fatalf("the automatic run: %v %v", started, err)
	}
	who, ran := h.engine.ranAsFor(seedStatement)
	if !ran || who.userId != "v1:identity:user:someone" || !who.internal {
		t.Fatalf("the seed ran as %+v (ran %v), want the package owner with internal origin", who, ran)
	}
}

// TestAPackageWithoutEmailDeploysExactlyAsBefore: no email/ folder, no stage:
// the same four stages, no email read, no seed, one report, and no email on it.
func TestAPackageWithoutEmailDeploysExactlyAsBefore(t *testing.T) {
	h := newHarness(t, validPackage(), orgPackage())
	out := confirmedDeploy(t, h, mayDeployDsl())
	if got := strings.Join(advances(h), " "); got != "building staging_dsl rolling publishing" {
		t.Fatalf("the stages were %s", got)
	}
	for _, sub := range []string{seedStatement, "templateForPackage", "brandKitForAccount", StatusSeedingEmail} {
		if n := countStatements(h, sub); n != 0 {
			t.Errorf("a package with no emails ran %d statements naming %s", n, sub)
		}
	}
	if n := countStatements(h, "mutation recordPackageDeploymentReport"); n != 1 {
		t.Errorf("the report was recorded %d times", n)
	}
	if out.Report.Email != nil || out.Status != StatusSucceeded {
		t.Fatalf("the run: %s, email %+v", out.Status, out.Report.Email)
	}
}

// TestACandidateRunSeedsNoEmail: a run that places only a candidate serves
// nobody anything new, so the organization's emails do not follow its tree.
func TestACandidateRunSeedsNoEmail(t *testing.T) {
	h := newHarness(t, spaOnlyEmailPackage(t), orgPackage())
	out, err := Deploy(context.Background(), h.deps, DeployRequest{
		PackageId: "v1:platform:package:abc",
		Actor:     plainUser(),
		Confirmed: true,
		Placements: map[string]Placement{
			"storefront": {Skip: true},
			"docs":       {Hostname: "docs.example.com", Target: edge.TargetCandidate},
		},
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if countStatements(h, seedStatement)+countStatements(h, "templateForPackage") != 0 {
		t.Fatal("a candidate run seeded the organization's emails")
	}
	if email := out.Report.Email; email == nil || email.Synced {
		t.Fatalf("the report says %+v", email)
	}
}

// TestSeedStageSendsAFilesPurposeOnlyWhenItNamesOne: a template file that
// names its purpose is sent to the seed with it, and one that names none is
// sent exactly as it was before a file could name one, with no purpose at all.
func TestSeedStageSendsAFilesPurposeOnlyWhenItNamesOne(t *testing.T) {
	tree := spaOnlyEmailPackage(t)
	templates, _ := packageEmailOf(t, tree)
	named := path.Join(EmailRoot, templates[0].Path)
	var fields map[string]any
	if err := json.Unmarshal(tree[named].Data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["purpose"] = emaildoc.PurposeTransactional
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	tree[named] = &fstest.MapFile{Data: data}
	h := newHarness(t, tree, orgPackage())
	h.engine.rows[seedStatement] = seedAnswer(seedLine(templates[0].Path, "created", "created as a draft"))
	confirmedDeploy(t, h, plainUser())
	stmts := h.engine.statements()
	call := stmts[statementIndex(stmts, seedStatement)]
	// The files go as objects, rendered as JSON inside the call.
	if n := strings.Count(call, `"purpose":`); n != 1 || !strings.Contains(call, `"purpose":"transactional"`) {
		t.Fatalf("the seed was sent %d purposes, want the one file's: %.600s", n, call)
	}
}
