package packages

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"
	"testing/fstest"
)

// analyze_email_test.go -- what analysis says about a package's email/ folder
// (email as code, section 2 of
// docs/superpowers/specs/2026-11-05-email-as-code-design.md): how many
// templates and whether a brand kit, each file the seed will skip and why, and
// nothing at all for a package with no email/ folder, which deploys exactly as
// it did.

// emailPackage is validPackage with an email/ folder: the emaildoc package
// fixture (two templates, one with a picture beside it, and a brand kit with
// its pictures), copied in as a repository holds it.
func emailPackage(t *testing.T) fstest.MapFS {
	t.Helper()
	p := validPackage()
	fixture := os.DirFS("../compose/emaildoc/testdata/package")
	err := fs.WalkDir(fixture, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fixture, name)
		if err != nil {
			return err
		}
		p[path.Join(EmailRoot, name)] = &fstest.MapFile{Data: data}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAnalyzeReportsEmail: a package's email/ folder is reported as the deploy
// will seed it: its templates counted and its brand kit, with nothing to skip.
func TestAnalyzeReportsEmail(t *testing.T) {
	rep, err := Analyze(emailPackage(t), Options{})
	if err != nil || !rep.OK {
		t.Fatalf("a package with emails: %v %+v", err, rep.Problems)
	}
	if rep.Email == nil || rep.Email.Templates != 2 || !rep.Email.Kit || len(rep.Email.Problems) != 0 {
		t.Fatalf("the email report is %+v, want 2 templates and a kit", rep.Email)
	}
	if len(rep.Deployables) != 2 || len(rep.DslDomains) != 1 {
		t.Fatalf("the rest of the package was not analyzed: %+v %+v", rep.Deployables, rep.DslDomains)
	}
}

// TestAnalyzeEmailProblemsAreNotFatal: a file the seed cannot use is reported
// with its path in the package and the sentence why, and the package still
// deploys: a broken email must not block a storefront fix. The problems ride
// the email report, not the package's problems, which are about the deploy.
func TestAnalyzeEmailProblemsAreNotFatal(t *testing.T) {
	p := emailPackage(t)
	p["email/templates/Not_A_Slug.email.json"] = file(`{"name": "Shouting", "subject": "Hi", "textBody": "Hi."}`)
	p["email/templates/broken.email.json"] = file("{")
	rep, err := Analyze(p, Options{})
	if err != nil || !rep.OK {
		t.Fatalf("a package with a broken email file was refused: %v %+v", err, rep.Problems)
	}
	if rep.Email == nil || rep.Email.Templates != 2 || !rep.Email.Kit {
		t.Fatalf("the email report is %+v, want the 2 good templates and the kit", rep.Email)
	}
	got := map[string]string{}
	for _, problem := range rep.Email.Problems {
		got[problem.Path] = problem.Message
	}
	for _, path := range []string{"email/templates/Not_A_Slug.email.json", "email/templates/broken.email.json"} {
		if strings.TrimSpace(got[path]) == "" {
			t.Errorf("no sentence for %s in %+v", path, rep.Email.Problems)
		}
	}
	if len(got) != 2 {
		t.Errorf("the email problems are %+v, want the two broken files", rep.Email.Problems)
	}
	for _, problem := range rep.Problems {
		if strings.Contains(problem.Message, "email") {
			t.Errorf("an email file's problem reached the package's problems: %+v", problem)
		}
	}
}

// TestAnalyzeWithoutEmailIsUnchanged: a package with no email/ folder reports
// no email at all, stores no email key on the row, and keeps its plan
// fingerprint, so an automatic deploy that confirmed itself before email as
// code still does.
func TestAnalyzeWithoutEmailIsUnchanged(t *testing.T) {
	rep, err := Analyze(validPackage(), Options{})
	if err != nil || rep.Email != nil {
		t.Fatalf("a package with no email folder: %v, email %+v", err, rep.Email)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"email"`)) {
		t.Fatalf("the stored report gained an email key: %s", raw)
	}
	if fp := PlanFingerprint(rep); strings.Contains(fp, "email=") {
		t.Fatalf("the plan fingerprint of a package with no emails names them: %s", fp)
	}
}

// TestThePlanNamesWhetherAPackageSeedsEmailsNotWhatTheySay: whether a deploy
// writes an organization's templates, and its brand kit, is part of the plan a
// person said yes to, as a DSL domain's name is; what the emails say is not,
// as a domain's constructs are not. So an automatic deploy that edits a
// template confirms itself, and one that first brings an email folder or a
// brand kit waits for a person.
func TestThePlanNamesWhetherAPackageSeedsEmailsNotWhatTheySay(t *testing.T) {
	fingerprint := func(p fstest.MapFS) string {
		t.Helper()
		rep, err := Analyze(p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return PlanFingerprint(rep)
	}
	without, with := fingerprint(validPackage()), fingerprint(emailPackage(t))
	if without == with {
		t.Fatal("bringing an email folder did not change the plan")
	}
	edited := emailPackage(t)
	edited["email/templates/thanks.email.json"] = file(`{"name": "Thank you note", "subject": "Thank you so much", "textBody": "Hello again."}`)
	edited["email/templates/reorder.email.json"] = file(`{"name": "Reorder", "subject": "Time to reorder", "textBody": "Hello."}`)
	if fingerprint(edited) != with {
		t.Fatal("editing and adding templates changed the plan")
	}
	noKit := emailPackage(t)
	delete(noKit, "email/brand.json")
	if fingerprint(noKit) == with {
		t.Fatal("bringing a brand kit did not change the plan")
	}
}
