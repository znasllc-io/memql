package packages

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"

	"github.com/znasllc-io/memql/component/compose/emaildoc"
	"github.com/znasllc-io/memql/component/edge"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/logger"
)

// email_seed.go -- the seeding_email stage: a package's email/ files (email as
// code, docs/superpowers/specs/2026-11-05-email-as-code-design.md section 3)
// synced into the package's organization on deploy.
//
// # Where it runs
//
// After the roll and before the publish (stageOrder): a template may use the
// DSL this deploy just rolled, and the stage never fails the deploy, so it can
// stand before the publish without ever stopping it. Rollback never runs it
// (rollback.go has no path here), so a rollback touches no email row.
//
// # What it sends
//
// The email/ folder of the snapshot the run analysed, read again exactly as
// analysis read it (emaildoc.ReadPackageEmail), so the documents and hashes are
// the package's own and a file analysis skipped is skipped here too. A template
// file that names its purpose sends it, and one that names none sends none; the
// purpose is part of the file's hash (emaildoc's package.go). A file whose hash
// the organization already holds -- as the file its template was
// last synced from, or as the version waiting on it -- is counted unchanged and
// not sent, read as the deploy's actor (templateForPackage, brandKitForAccount):
// a deploy that changed no email sends nothing and never enters the stage. The
// rest go to campaignSeedPackageEmail, the one writer of what a package makes
// (component/campaigns/package_seed.go), whose rules decide every row; this
// stage decides nothing about a template. They go in calls of at most
// seedBatchBytes of documents, so a package's 200 templates are never one
// statement the size of all of them; a file larger than that goes alone.
//
// # As whom
//
// The deploy's actor as the context carries it: the person who confirmed the
// run, or, on an automatic run, the package owner whose identity startAutoRun
// borrows -- and the engine judges a borrowed identity's organization access by
// that person's own role and memberships (organizationCapabilityDecision). The
// builtin refuses a call without internal origin, so the call goes through the
// store's one stamp (executeInternal); the permissions are the actor's, exactly
// those of a person's save.
//
// # It never fails the deploy
//
// Every answer is a line on the run's report (report.email.seeded), a refusal
// included, and nothing is rolled back: each file is one row the seed writes
// whole, so a deploy that runs again does only what is still different. A call
// the engine refuses stops the stage, and every file it had not answered gets
// that sentence, because the next call would meet the same refusal. Only the
// stage's own status write can stop the run, as every stage's can.
//
// # When it does nothing
//
// No email/ folder: seedsEmail says no, and the run is exactly what it was
// before the stage existed (TestAPackageWithoutEmailDeploysExactlyAsBefore). A
// package that belongs to no organization: a note says so. A run that places
// only candidates: the candidate is not what anyone is served, so the
// organization's emails do not follow its tree, as the DSL domains a package
// ships do not (writesDslDomains).

// seedBatchBytes bounds the documents one seed call carries.
const seedBatchBytes = 8 << 20

// seedsEmail is whether a run seeds its package's emails: it has an email/
// folder, and it is not a run that places only candidates. Decided from the
// plan, as writesDslDomains is, because it comes before the publish.
func seedsEmail(rep *Report, placements map[string]Placement, bundles map[string]edge.Bundle) bool {
	if rep == nil || rep.Email == nil {
		return false
	}
	serving, candidates := 0, 0
	for _, dep := range rep.Deployables {
		p := placements[dep.Name]
		if _, built := bundles[dep.Name]; p.Skip || !built {
			continue
		}
		if p.Target == edge.TargetCandidate {
			candidates++
		} else {
			serving++
		}
	}
	return serving > 0 || candidates == 0
}

// seedFile is one file to send: what the builtin is given for it, and the
// size of its document.
type seedFile struct {
	path string
	arg  map[string]any
	size int
}

// seedEmail runs the stage on the run's report (see the header).
func (d *Deps) seedEmail(ctx context.Context, tree fs.FS, pkg map[string]any, rep *Report, out *DeployOutcome) error {
	email := rep.Email
	defer d.recordSeed(ctx, rep, out)
	account := strings.TrimSpace(rowString(pkg, "accountId"))
	if account == "" {
		email.Note = "This package belongs to no organization, so its emails were not seeded. Choose its organization, then deploy again."
		return nil
	}
	sub, err := fs.Sub(tree, EmailRoot)
	var (
		templates []emaildoc.PackageTemplate
		kit       *emaildoc.PackageKit
	)
	if err == nil {
		templates, kit, _, err = emaildoc.ReadPackageEmail(sub)
	}
	if err != nil {
		email.Note = "The email folder could not be read again, so no email was seeded: " + err.Error()
		return nil
	}
	if len(templates) == 0 && kit == nil {
		return nil // nothing in the folder can be used; analysis said why
	}
	name := rep.Name
	email.Synced = true
	var kitFile *seedFile
	if kit != nil && d.emailChanged(ctx, fmt.Sprintf("query brandKitForAccount(accountId: %s)", langparser.QuoteString(account)), kit.Hash) {
		object := map[string]any{}
		if err := json.Unmarshal(kit.JSON, &object); err != nil {
			email.Seeded = append(email.Seeded, EmailSeedLine{Path: packageKitFile, Outcome: seedOutcomeFailed, Message: "the brand kit can't be sent: " + err.Error()})
		} else {
			kitFile = &seedFile{path: packageKitFile, arg: map[string]any{"kit": object, "contentHash": kit.Hash}, size: len(kit.JSON)}
		}
	} else if kit != nil {
		email.Unchanged++
	}
	var files []seedFile
	for _, tpl := range templates {
		query := fmt.Sprintf("query templateForPackage(accountId: %s, package: %s, path: %s)",
			langparser.QuoteString(account), langparser.QuoteString(name), langparser.QuoteString(tpl.Path))
		if !d.emailChanged(ctx, query, tpl.Hash) {
			email.Unchanged++
			continue
		}
		raw, err := tpl.Document.JSON()
		document := map[string]any{}
		if err == nil {
			err = json.Unmarshal(raw, &document)
		}
		if err != nil {
			email.Seeded = append(email.Seeded, EmailSeedLine{Path: tpl.Path, Outcome: seedOutcomeFailed, Message: "the email can't be sent: " + err.Error()})
			continue
		}
		arg := map[string]any{"path": tpl.Path, "name": tpl.Name, "document": document, "contentHash": tpl.Hash}
		if tpl.Purpose != "" {
			// Only a file that names its purpose sends one, so a file that names
			// none is sent exactly as it was before a file could name one.
			arg["purpose"] = tpl.Purpose
		}
		files = append(files, seedFile{path: tpl.Path, arg: arg, size: len(raw)})
	}
	if kitFile == nil && len(files) == 0 {
		return nil // every file is already what the organization holds
	}

	if err := d.Store.advance(ctx, out.DeploymentId, StatusSeedingEmail); err != nil {
		return err
	}
	batches := seedBatches(kitFile, files)
	for i, batch := range batches {
		lines, err := d.callSeed(ctx, account, name, batch)
		if err != nil {
			sentence := seedRefusal(err)
			d.log().Warn("packages: the organization refused this deploy's emails; the deploy goes on",
				"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
				"deployment", out.DeploymentId, "err", err)
			// This call's files and every later call's: the next call would
			// meet the same refusal.
			for _, unanswered := range batches[i:] {
				if unanswered.kit != nil {
					email.Seeded = append(email.Seeded, EmailSeedLine{Path: unanswered.kit.path, Outcome: seedOutcomeFailed, Message: sentence})
				}
				for _, f := range unanswered.templates {
					email.Seeded = append(email.Seeded, EmailSeedLine{Path: f.path, Outcome: seedOutcomeFailed, Message: sentence})
				}
			}
			return nil
		}
		email.Seeded = append(email.Seeded, lines...)
	}
	return nil
}

// The seed's own words for what a stage line can say of a file it never
// answered.
const (
	seedOutcomeFailed = "failed"
	packageKitFile    = "brand.json"
)

// seedBatch is one call's files: the kit, when it is in this call, and the
// templates.
type seedBatch struct {
	kit       *seedFile
	templates []seedFile
}

// seedBatches cuts the files into calls of at most seedBatchBytes of
// documents, the kit in the first, in the seed's own order.
func seedBatches(kit *seedFile, files []seedFile) []seedBatch {
	var batches []seedBatch
	current, size := seedBatch{kit: kit}, 0
	if kit != nil {
		size = kit.size
	}
	for _, f := range files {
		if (current.kit != nil || len(current.templates) > 0) && size+f.size > seedBatchBytes {
			batches = append(batches, current)
			current, size = seedBatch{}, 0
		}
		current.templates = append(current.templates, f)
		size += f.size
	}
	if current.kit != nil || len(current.templates) > 0 {
		batches = append(batches, current)
	}
	return batches
}

// emailChanged reads, as the deploy's actor, what the organization holds for
// one file, and says whether the file's hash is new to it: neither the hash it
// was last synced from nor the hash waiting. A read that fails, or finds
// nothing, is a change, and the seed decides.
func (d *Deps) emailChanged(ctx context.Context, query, hash string) bool {
	row, err := d.Store.queryOne(ctx, query)
	if err != nil || row == nil {
		return true
	}
	for _, field := range []string{"packageSource", "pendingVersion"} {
		if object, ok := row[field].(map[string]any); ok && rowString(object, "contentHash") == hash {
			return false
		}
	}
	return true
}

// callSeed sends one batch and answers the seed's line for each file.
func (d *Deps) callSeed(ctx context.Context, account, name string, batch seedBatch) ([]EmailSeedLine, error) {
	templates := make([]any, 0, len(batch.templates))
	for _, f := range batch.templates {
		templates = append(templates, f.arg)
	}
	args := map[string]any{"accountId": account, "package": name, "templates": templates}
	if batch.kit != nil {
		args["brandKit"] = batch.kit.arg
	}
	call, err := langparser.RenderCall("campaignSeedPackageEmail", args)
	if err != nil {
		return nil, err
	}
	rows, err := d.Store.executeInternal(ctx, "builtin "+call)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the organization's email answered nothing")
	}
	list, _ := rows[0]["results"].([]any)
	lines := make([]EmailSeedLine, 0, len(list))
	for _, item := range list {
		line, _ := item.(map[string]any)
		lines = append(lines, EmailSeedLine{Path: rowString(line, "path"), Outcome: rowString(line, "outcome"), Message: rowString(line, "message")})
	}
	return lines, nil
}

// seedRefusal is the sentence a refused seed call leaves on each file: the
// engine's own, without the statement it was refusing.
func seedRefusal(err error) string {
	return strings.TrimPrefix(err.Error(), "campaignSeedPackageEmail: ")
}

// recordSeed records the run's report again, with what the stage did. A
// warning rather than a failure, as the analysis's own record is: the emails
// were seeded whether or not their lines land on the row.
func (d *Deps) recordSeed(ctx context.Context, rep *Report, out *DeployOutcome) {
	if err := d.Store.recordReport(ctx, out.DeploymentId, rep, ""); err != nil {
		d.log().Warn("packages: could not record what this deploy did with its emails",
			"component", "packages.pipeline", logger.Subject(packageDeploymentConcept, out.DeploymentId),
			"deployment", out.DeploymentId, "err", err)
	}
}
