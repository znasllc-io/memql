package campaigns

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/compose/emaildoc"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// package_seed.go -- email as code: the email files of a package seeded into
// its organization when it is deployed (campaignSeedPackageEmail), and the
// newer version a seed leaves waiting on a template or on the brand kit, made
// current (campaignUsePackageVersion) or set aside
// (campaignDismissPackageVersion).
//
// # What a row records
//
// A template or kit a package made records what it was last synced from,
// packageSource {package, path, contentHash, syncedRevision}: the file, the
// hash of the version synced, and the row's revision (createdAt) right after
// that sync. A newer version of the file that may not be written over the row
// waits beside it, pendingVersion: {name, purpose, document, contentHash, at}
// on a template (purpose only when the file names one), {kit, contentHash, at}
// on a kit. Only this file writes either. Every other write leaves both as
// stored by not naming them (template.go, "What a save leaves as it is").
//
// # A file's purpose
//
// A template file may name its purpose, marketing or transactional (owner's
// decision 2026-11-28; emaildoc's package.go). It travels with the file's
// content and nowhere else: a template the file creates takes it, a draft the
// file updates in place takes it, a version that waits carries it, and Use it
// applies it. The purpose is part of the file's hash, so a file whose only
// change is its purpose is a change like any other. A file that names none is
// a file as it was before one could: the template keeps whatever purpose it has
// (none, on one the file creates, which reads as marketing).
//
// A waiting version is cleared by writing {}: the concept refuses a null
// object, and a write cannot take a field out of a row. So a client applies one
// rule: a version waits when pendingVersion has a contentHash.
//
// # The rules, in their order
//
// For each file the first rule that holds decides (seedRule):
//
//  1. the organization has no template for the file: it is created, a draft,
//     under the id made from the organization, the package and the path
//     (packageTemplateID), which is the one id the file ever has;
//  2. unchanged: the file's hash is the one last synced, or the one waiting;
//  3. archived: left as it is;
//  4. MemQL is writing it: left as it is ("skipped: MemQL is writing it");
//  5. a draft nobody wrote since the sync (its revision is the one the sync
//     recorded): updated in place, still a draft;
//  6. anything else (edited since the sync, or ready): the file's version
//     waits, and the template keeps what it has, and keeps sending it.
//
// The kit takes the same rules on the organization's kit, which has no status
// and no composition (kitSeedRule). The kit's line comes first, then each
// template's, in path order: one line per file.
//
// # Never over a person's work
//
// The seed reads a file's row once (templateForPackage, or the kit), decides,
// and renders the file's version as a save renders it, holding no lock
// (template.go, "Render first, lock after"): what a create or an update stores
// is what sends, and a version that waits is one that can be used. Then it
// takes the row's gate, the one every save, publish, composition, Use and
// Dismiss takes, reads the row fresh, and decides again. An update in place is
// a save checked against the revision the seed read: when the row is no
// longer at it, somebody wrote it in between, and the file's version waits
// instead. Nothing is retried, so nothing written in between is written over.
//
// A seed never publishes and never deletes, and it never writes a template
// while MemQL writes it (a composition's email would go to a copy).
//
// # A seed stopped part way
//
// Each file is one write of one row, which lands whole or not at all, and the
// row records the hash it was synced from in that same write. A deploy that
// stops part way therefore leaves every row it touched consistent, and running
// it again finds those unchanged and does the rest: it converges, with one
// template per file, because a file's template has one id.
//
// # Who may
//
// Only the package deploy calls the seed, as the deploy's actor with internal
// origin. A builtin cannot be @serverOnly, so the handler refuses every other
// origin before it reads anything, as ingestFeedback does. The seed then needs
// what a person's save needs: an active organization and permission to write
// its templates. Use and Dismiss are a person's acts, with the same permission
// and the revision the person read. Use on a ready template puts the version
// live, so it is refused wherever publishing that version would be
// (template.go, publishCheck), judged by the purpose the template will have:
// the version's when it names one, else the template's own.

// The outcome of one file, in the order the rules are taken.
const (
	seedCreated   = "created"
	seedUnchanged = "unchanged"
	seedArchived  = "archived"
	seedWriting   = "writing"
	seedUpdated   = "updated"
	seedWaiting   = "waiting"
	seedFailed    = "failed"
)

// packageKitPath is the kit's file, as its line and its sync record name it.
const packageKitPath = "brand.json"

// maxPackageNameChars bounds the package name a sync record keeps.
const maxPackageNameChars = 200

var (
	// packageTemplatePathPattern is a template file's path in the email folder.
	packageTemplatePathPattern = regexp.MustCompile(`^templates/[a-z0-9]+(-[a-z0-9]+)*\.email\.json$`)
	contentHashPattern         = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// What each outcome says on its line, after the file's path.
var (
	templateSays = map[string]string{
		seedCreated: "created as a draft", seedUnchanged: "not changed", seedArchived: "skipped: the template is archived",
		seedWriting: "skipped: MemQL is writing it", seedUpdated: "updated in place, still a draft",
		seedWaiting: "a newer version is waiting for a person to use or dismiss it",
	}
	kitSays = map[string]string{
		seedCreated: "created the brand kit", seedUnchanged: "not changed", seedUpdated: "updated the brand kit",
		seedWaiting: "a newer version is waiting for a person to use or dismiss it",
	}
)

var (
	errSeedOrganization  = errors.New("choose the organization the package is deployed into, while signed in")
	errSeedPackage       = errors.New("name the package, in up to 200 characters on one line")
	errSeedFiles         = errors.New("list the package's template files")
	errSeedKit           = errors.New("send the brand kit as its kit and its content hash")
	errSeedTooManyFiles  = fmt.Errorf("a package carries at most %d templates", emaildoc.MaxPackageTemplates)
	errSeedFileShape     = errors.New("each file is its path, name, document and content hash")
	errSeedPath          = errors.New("the path must be templates/<slug>.email.json, with a slug of 1 to 80 lowercase letters, digits and dashes")
	errSeedName          = errors.New("the name must be 1 to 200 characters on one line")
	errSeedPurpose       = errors.New("the purpose must be marketing or transactional")
	errSeedHash          = errors.New("the file has no content hash")
	errSeedNoDocument    = errors.New("the file has no email in it")
	errSeedNoKit         = errors.New("the file has no brand kit in it")
	errSeedListedTwice   = errors.New("this file is listed twice; it was synced once")
	errSeedStopped       = errors.New("the deploy stopped before this file was synced")
	errSeedTemplateTaken = errors.New("this file's template id is used by a template you can't open")
	errSeedTemplateGone  = errors.New("the template this file made can't be found")
	errSeedKitGone       = errors.New("the brand kit can't be found")

	errChoosePackageVersion = errors.New("choose a template, or an organization for its brand kit, and the revision you read")
	errPackageTemplateGone  = errors.New("template not found")
	errNothingWaiting       = errors.New("nothing from the package is waiting on this template")
	errNothingWaitingOnKit  = errors.New("nothing from the package is waiting on this brand")
	errBrandGateUnavailable = errors.New("brand write coordination is unavailable")
)

// errSeedPackageEmailClientOrigin is the package seed reached by anything but
// the package deploy. A builtin cannot carry @serverOnly (the loader refuses
// it), so, as with ingestFeedback, the handler keys on origin and the DSL
// declaration carries no @sdk.
var errSeedPackageEmailClientOrigin = errors.New("campaigns.seedPackageEmail: package email is synced by the package deploy and refuses a call from a client")

// packageTemplateID is the id of the template a package file makes in an
// organization: the same for every deploy, replica and retry, so that a file
// has one template however often it is seeded. It mirrors sourceTemplateID.
func packageTemplateID(accountID, pkg, path string) string {
	sum := sha256.Sum256([]byte("memql/campaigns/template-package\x00" + accountID + "\x00" + pkg + "\x00" + path))
	return hex.EncodeToString(sum[:])[:32]
}

// packageSync is a row's packageSource.
type packageSync struct{ pkg, path, contentHash, syncedRevision string }

func syncOf(row map[string]any) packageSync {
	object, _ := row["packageSource"].(map[string]any)
	return packageSync{str(object, "package"), str(object, "path"), str(object, "contentHash"), str(object, "syncedRevision")}
}

// syncedAt is the sync record of a write at revision of the file version hash.
func syncedAt(pkg, path, hash string, revision time.Time) packageSync {
	return packageSync{pkg, path, hash, revisionText(revision)}
}

func (s packageSync) object() map[string]any {
	return map[string]any{"package": s.pkg, "path": s.path, "contentHash": s.contentHash, "syncedRevision": s.syncedRevision}
}

// untouched says nobody wrote the row since the sync: its revision is the one
// the sync recorded.
func (s packageSync) untouched(row map[string]any) bool {
	synced := templateTime(s.syncedRevision)
	return s.syncedRevision != "" && !synced.IsZero() && synced.Equal(templateTime(row["createdAt"]))
}

// waitingVersion is a row's pendingVersion: on a template its name, document
// and the purpose its file named (empty when it named none), on a kit its kit.
type waitingVersion struct {
	name, purpose, hash string
	document            map[string]any
	kit                 map[string]any
}

// waitingOf reads what waits on a row, and says whether anything does: a
// version waits when it has a content hash ({} is one used or dismissed).
func waitingOf(row map[string]any) (waitingVersion, bool) {
	object, _ := row["pendingVersion"].(map[string]any)
	v := waitingVersion{name: str(object, "name"), purpose: str(object, "purpose"), hash: str(object, "contentHash")}
	v.document, _ = object["document"].(map[string]any)
	v.kit, _ = object["kit"].(map[string]any)
	return v, v.hash != ""
}

// noneWaiting is what a write that clears the waiting version writes.
func noneWaiting() map[string]any { return map[string]any{} }

func revisionText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// sameRevision says two readings of a row are of the same version.
func sameRevision(a, b map[string]any) bool {
	at := templateTime(a["createdAt"])
	return !at.IsZero() && at.Equal(templateTime(b["createdAt"]))
}

// seedRule is what the seed does with a file whose hash is hash, given the
// template the package made from it (nil when there is none): the first of the
// rules (see the header) that holds.
func seedRule(row map[string]any, hash string) string {
	if row == nil {
		return seedCreated
	}
	sync := syncOf(row)
	waiting, _ := waitingOf(row)
	c, composed := compositionFromRow(row)
	switch {
	case hash != "" && (hash == sync.contentHash || hash == waiting.hash):
		return seedUnchanged
	case str(row, "status") == templateStatus["archive"]:
		return seedArchived
	case composed && c.State == compositionWriting:
		return seedWriting
	case str(row, "status") == templateStatus["save"] && sync.untouched(row):
		return seedUpdated
	}
	return seedWaiting
}

// kitSeedRule is seedRule for the organization's kit (nil when it has none).
func kitSeedRule(row map[string]any, hash string) string {
	if row == nil {
		return seedCreated
	}
	sync := syncOf(row)
	waiting, _ := waitingOf(row)
	switch {
	case hash != "" && (hash == sync.contentHash || hash == waiting.hash):
		return seedUnchanged
	case sync.untouched(row):
		return seedUpdated
	}
	return seedWaiting
}

// seedFile is one template file as the deploy sent it, read before anything
// is: problem is why it cannot be used. purpose is the one the file names, or
// empty when it names none.
type seedFile struct {
	path, name, purpose, hash string
	document                  emaildoc.Document
	problem                   error
}

// seedKitFile is brand.json as the deploy sent it: the kit as a save checks
// it, and its hash.
type seedKitFile struct {
	sent    sentKit
	hash    string
	problem error
}

// packageLine is the answer for one file.
type packageLine struct{ path, outcome, message string }

func (l packageLine) object() map[string]any {
	return map[string]any{"path": l.path, "outcome": l.outcome, "message": l.message}
}

// failedLine is a file that could not be synced, with the sentence that says
// why. A deploy that stopped says so rather than in the database's words.
func failedLine(ctx context.Context, path string, err error) packageLine {
	if ctx.Err() != nil {
		err = errSeedStopped
	}
	return packageLine{path: path, outcome: seedFailed, message: err.Error()}
}

// handleSeedPackageEmail implements integration.campaigns.seedPackageEmail.
func (w *Worker) handleSeedPackageEmail(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return nil, errSeedPackageEmailClientOrigin
	}
	ctx = memql.ContextWithFreshRead(ctx)
	accountID, pkg := bare(strings.TrimSpace(argString(args, "accountId"))), argString(args, "package")
	if accountID == "" || callerUserID(ctx) == "" {
		return nil, errSeedOrganization
	}
	if !validPackageName(pkg) {
		return nil, errSeedPackage
	}
	list, ok := anyList(args["templates"])
	if !ok {
		return nil, errSeedFiles
	}
	if len(list) > emaildoc.MaxPackageTemplates {
		return nil, errSeedTooManyFiles
	}
	var kit *seedKitFile
	if raw := args["brandKit"]; raw != nil {
		object, ok := raw.(map[string]any)
		if !ok {
			return nil, errSeedKit
		}
		read := readSeedKit(object)
		kit = &read
	}
	files := readSeedFiles(list)

	if w.templateGate == nil {
		return nil, errTemplateGateUnavailable
	}
	if w.brandGate == nil {
		return nil, errBrandGateUnavailable
	}
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return nil, err
	}
	if !w.mayWriteTemplates(ctx, accountID) {
		return nil, errTemplateNeedsWrite
	}
	lines := make([]map[string]any, 0, len(files)+1)
	if kit != nil {
		lines = append(lines, w.seedKit(ctx, accountID, pkg, *kit).object())
	}
	for _, f := range files {
		lines = append(lines, w.seedTemplate(ctx, accountID, pkg, f).object())
	}
	return resultNode("campaignPackageEmailSeeded", map[string]any{"results": lines})
}

// anyList reads a list argument.
func anyList(v any) ([]any, bool) {
	switch list := v.(type) {
	case []any:
		return list, true
	case []map[string]any:
		out := make([]any, len(list))
		for i := range list {
			out[i] = list[i]
		}
		return out, true
	}
	return nil, false
}

// readSeedFiles reads the template files the deploy sent, in path order. A
// path listed twice is seeded once.
func readSeedFiles(list []any) []seedFile {
	files := make([]seedFile, 0, len(list))
	for _, item := range list {
		files = append(files, readSeedFile(item))
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].path < files[j].path })
	listed := map[string]bool{}
	for i := range files {
		if files[i].problem != nil {
			continue
		}
		if listed[files[i].path] {
			files[i].problem = errSeedListedTwice
		}
		listed[files[i].path] = true
	}
	return files
}

// readSeedFile reads one template file and checks it as a save checks what it
// is sent: a name a template may have, a purpose when it names one, and an
// email document that parses.
func readSeedFile(item any) seedFile {
	object, _ := item.(map[string]any)
	f := seedFile{path: str(object, "path"), name: str(object, "name"), hash: str(object, "contentHash")}
	slug := strings.TrimSuffix(strings.TrimPrefix(f.path, "templates/"), ".email.json")
	rawPurpose, namesPurpose := object["purpose"]
	f.purpose, _ = rawPurpose.(string)
	switch {
	case object == nil:
		f.problem = errSeedFileShape
	case !packageTemplatePathPattern.MatchString(f.path) || len(slug) > 80:
		f.problem = errSeedPath
	case strings.TrimSpace(f.name) == "" || utf8.RuneCountInString(f.name) > maxTemplateNameChars || strings.IndexFunc(f.name, unicode.IsControl) >= 0:
		f.problem = errSeedName
	case namesPurpose && !validPurpose(f.purpose, true):
		// Named, it is one of the two: an empty or misspelled one is not "none".
		f.problem = errSeedPurpose
	case !contentHashPattern.MatchString(f.hash):
		f.problem = errSeedHash
	case object["document"] == nil:
		f.problem = errSeedNoDocument
	}
	if f.problem != nil {
		return f
	}
	encoded, err := encodeDocument(object["document"])
	if err == nil {
		f.document, err = emaildoc.Parse(encoded)
	}
	if err != nil {
		f.problem = fmt.Errorf("the email can't be read: %w", err)
	}
	return f
}

// readSeedKit reads brand.json and checks the kit as a save checks it.
func readSeedKit(object map[string]any) seedKitFile {
	k := seedKitFile{hash: str(object, "contentHash")}
	switch {
	case !contentHashPattern.MatchString(k.hash):
		k.problem = errSeedHash
	case object["kit"] == nil:
		k.problem = errSeedNoKit
	default:
		k.sent, k.problem = checkSentKit(object["kit"])
	}
	return k
}

// seedTemplate seeds one template file and answers its line.
func (w *Worker) seedTemplate(ctx context.Context, accountID, pkg string, f seedFile) packageLine {
	if f.problem != nil {
		return failedLine(ctx, f.path, f.problem)
	}
	if ctx.Err() != nil {
		return failedLine(ctx, f.path, errSeedStopped)
	}
	// The one read of the file's row: which template it is, and whether
	// anything is to be done.
	seen, found, err := w.store.TemplateForPackage(ctx, accountID, pkg, f.path)
	if err != nil {
		return failedLine(ctx, f.path, err)
	}
	id := packageTemplateID(accountID, pkg, f.path)
	if found {
		id = bare(str(seen, "id"))
	} else {
		seen = nil
	}
	switch first := seedRule(seen, f.hash); first {
	case seedUnchanged, seedArchived, seedWriting:
		return packageLine{path: f.path, outcome: first, message: templateSays[first]}
	}
	// The file's purpose, when it names one, is the content's (see the header):
	// the render carries it to a create and to an update in place, and judges by
	// it. One that names none renders as before, naming no purpose, so a create
	// has none and an update leaves the template's as it is.
	rendered, err := w.renderTemplate(ctx, templateRequest{templateID: id, accountID: accountID, name: f.name, action: "save", document: f.document, purpose: f.purpose})
	if err != nil {
		return failedLine(ctx, f.path, err)
	}
	outcome, err := w.seedTemplateUnderLock(ctx, accountID, pkg, id, seen, f, rendered)
	if err != nil {
		return failedLine(ctx, f.path, err)
	}
	return packageLine{path: f.path, outcome: outcome, message: templateSays[outcome]}
}

// seedTemplateUnderLock decides a file under the template's gate, on the row
// as it is now, and writes what it decided. seen is the row the seed read
// before, or nil.
func (w *Worker) seedTemplateUnderLock(ctx context.Context, accountID, pkg, id string, seen map[string]any, f seedFile, rendered *renderedTemplate) (string, error) {
	release, err := w.lockTemplate(ctx, id)
	if err != nil {
		return "", err
	}
	defer release()
	// Looked at again: the render took time.
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return "", err
	}
	rows, err := w.store.rows(ctx, call("query", "templateById", arg{"templateId", id}))
	if err != nil {
		return "", err
	}
	var row map[string]any
	if len(rows) > 0 {
		row = rows[0]
	}
	outcome := seedRule(row, f.hash)
	switch {
	case row == nil && seen != nil:
		return "", errSeedTemplateGone
	case row != nil && !sameOrganization(accountID, str(row, "accountId")):
		return "", errTemplateOrgMoved
	case outcome == seedUpdated && (seen == nil || !sameRevision(seen, row)):
		// Written since the seed read it. The update is checked against the
		// revision read, and a write made in between is never written over:
		// the file's version waits instead.
		outcome = seedWaiting
	}
	switch outcome {
	case seedUnchanged, seedArchived, seedWriting:
		return outcome, nil
	}
	verb := auth.VerbUpdate
	if row == nil {
		verb = auth.VerbCreate
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, verb, auth.ResourceData) {
		return "", errTemplateNeedsWrite
	}
	switch outcome {
	case seedCreated:
		return outcome, w.createPackageTemplate(ctx, accountID, pkg, id, f, rendered)
	case seedUpdated:
		return outcome, w.updatePackageTemplate(ctx, pkg, id, row, f, rendered)
	}
	return seedWaiting, w.waitOnTemplate(ctx, pkg, id, row, f, rendered)
}

// createPackageTemplate creates a file's template, a draft, with the file's
// sync record.
func (w *Worker) createPackageTemplate(ctx context.Context, accountID, pkg, id string, f seedFile, rendered *renderedTemplate) error {
	revision := w.templateRevision(time.Time{})
	values := rendered.content.values(id, revision)
	values["accountId"] = accountID
	values["packageSource"] = syncedAt(pkg, f.path, f.hash, revision).object()
	if err := w.writeTemplate(ctx, "createTemplate", values); err != nil {
		if errors.Is(err, memql.ErrOrganizationRowForbidden) {
			return errSeedTemplateTaken
		}
		return err
	}
	return nil
}

// updatePackageTemplate writes a file's version over a draft nobody wrote
// since the sync. What the file does not say stays as the template has it.
func (w *Worker) updatePackageTemplate(ctx context.Context, pkg, id string, row map[string]any, f seedFile, rendered *renderedTemplate) error {
	prior := templateTime(row["createdAt"])
	if prior.IsZero() {
		return errTemplateNoRevision
	}
	content := rendered.content
	if content.sourceArtifactID == "" {
		content.sourceArtifactID = bare(str(row, "sourceArtifactId"))
	}
	content.composition = storedTemplate(row).composition
	revision := w.templateRevision(prior)
	values := content.values(id, revision)
	values["status"] = templateStatus["save"] // still a draft: only a draft is updated in place
	values["packageSource"] = syncedAt(pkg, f.path, f.hash, revision).object()
	if _, waits := waitingOf(row); waits {
		values["pendingVersion"] = noneWaiting() // older than the version written
	}
	return w.writeTemplate(ctx, "updateTemplate", values)
}

// waitOnTemplate leaves a file's version waiting on a template that keeps
// what it has: its content, status and composition are written back as they
// are, so a ready template keeps sending what it sends.
func (w *Worker) waitOnTemplate(ctx context.Context, pkg, id string, row map[string]any, f seedFile, rendered *renderedTemplate) error {
	prior := templateTime(row["createdAt"])
	if prior.IsZero() {
		return errTemplateNoRevision
	}
	revision := w.templateRevision(prior)
	content := storedTemplate(row)
	composition, err := compositionKeptInStep(content.composition, prior, revision)
	if err != nil {
		return err
	}
	content.composition = composition
	values := content.values(id, revision)
	values["status"] = str(row, "status")
	pending := map[string]any{"name": f.name, "document": rendered.content.document, "contentHash": f.hash, "at": revisionText(w.nowUTC())}
	if f.purpose != "" {
		pending["purpose"] = f.purpose // applied by Use it, and judged by it there
	}
	values["pendingVersion"] = pending
	if syncOf(row).pkg == "" {
		// A template the package did not make (one saved under the id this
		// file has): what waits says where it is from, and nothing was synced.
		values["packageSource"] = packageSync{pkg: pkg, path: f.path}.object()
	}
	return w.writeTemplate(ctx, "updateTemplate", values)
}

// compositionKeptInStep is the stored composition for a write that changes no
// content: one in step with the row (its baseRevision is the row's revision)
// stays in step, as rewriteComposition keeps it, so that its email still
// lands in place.
func compositionKeptInStep(stored map[string]any, prior, revision time.Time) (map[string]any, error) {
	if stored == nil {
		return nil, nil
	}
	c, ok := compositionFromRow(map[string]any{"composition": stored})
	if !ok || !c.BaseRevision.Equal(prior) {
		return stored, nil
	}
	c.BaseRevision = revision
	return c.object()
}

// seedKit seeds brand.json into the organization's kit and answers its line.
func (w *Worker) seedKit(ctx context.Context, accountID, pkg string, f seedKitFile) packageLine {
	if f.problem != nil {
		return failedLine(ctx, packageKitPath, f.problem)
	}
	if ctx.Err() != nil {
		return failedLine(ctx, packageKitPath, errSeedStopped)
	}
	seen, found, err := w.store.BrandKitForAccount(ctx, accountID)
	if err != nil {
		return failedLine(ctx, packageKitPath, err)
	}
	if !found {
		seen = nil
	}
	if first := kitSeedRule(seen, f.hash); first == seedUnchanged {
		return packageLine{path: packageKitPath, outcome: first, message: kitSays[first]}
	}
	kit, err := w.packageKit(ctx, f.sent)
	if err != nil {
		return failedLine(ctx, packageKitPath, err)
	}
	object, err := kitObject(kit)
	if err != nil {
		return failedLine(ctx, packageKitPath, err)
	}
	outcome, err := w.seedKitUnderLock(ctx, accountID, pkg, seen, f.hash, object)
	if err != nil {
		return failedLine(ctx, packageKitPath, err)
	}
	return packageLine{path: packageKitPath, outcome: outcome, message: kitSays[outcome]}
}

// packageKit is the kit a file holds, as a save makes it: a picture it names
// in the Library is read as the deploy's actor, in a render slot.
func (w *Worker) packageKit(ctx context.Context, sent sentKit) (emaildoc.BrandKit, error) {
	if sent.kit != nil {
		return *sent.kit, nil
	}
	release, err := acquireRenderSlot(ctx)
	if err != nil {
		if errors.Is(err, errPreviewBusy) {
			err = errTemplateSaveBusy
		}
		return emaildoc.BrandKit{}, err
	}
	defer release()
	return w.fillKitPictures(ctx, sent)
}

// kitObject is a kit as the JSON object a row stores.
func kitObject(kit emaildoc.BrandKit) (map[string]any, error) {
	canonical, err := kit.JSON()
	if err != nil {
		return nil, fmt.Errorf("brand kit: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(canonical, &object); err != nil {
		return nil, fmt.Errorf("brand kit: %w", err)
	}
	return object, nil
}

// seedKitUnderLock decides brand.json under the organization's brand gate, on
// the kit as it is now, and writes what it decided. seen is the kit the seed
// read before, or nil.
func (w *Worker) seedKitUnderLock(ctx context.Context, accountID, pkg string, seen map[string]any, hash string, kit map[string]any) (string, error) {
	release, err := w.lockBrand(ctx, accountID)
	if err != nil {
		return "", err
	}
	defer release()
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return "", err
	}
	row, found, err := w.store.BrandKitForAccount(ctx, accountID)
	if err != nil {
		return "", err
	}
	if !found {
		row = nil
	}
	outcome := kitSeedRule(row, hash)
	switch {
	case row == nil && seen != nil:
		return "", errSeedKitGone
	case outcome == seedUpdated && (seen == nil || !sameRevision(seen, row)):
		// Saved since the seed read it: as for a template, the version waits.
		outcome = seedWaiting
	}
	if outcome == seedUnchanged {
		return outcome, nil
	}
	verb := auth.VerbUpdate
	if row == nil {
		verb = auth.VerbCreate
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, verb, auth.ResourceData) {
		return "", errBrandNeedsWrite
	}
	var prior time.Time
	if row != nil {
		if prior = templateTime(row["createdAt"]); prior.IsZero() {
			return "", errBrandNoRevision
		}
	}
	revision := w.templateRevision(prior)
	values := map[string]any{"brandKitId": brandKitID(accountID), "versionTime": revisionText(revision)}
	mutation := "updateBrandKit"
	switch outcome {
	case seedCreated:
		mutation = "createBrandKit"
		values["accountId"] = accountID
		values["kit"] = kit
		values["packageSource"] = syncedAt(pkg, packageKitPath, hash, revision).object()
	case seedUpdated:
		values["kit"] = kit
		values["packageSource"] = syncedAt(pkg, packageKitPath, hash, revision).object()
		if _, waits := waitingOf(row); waits {
			values["pendingVersion"] = noneWaiting()
		}
	default:
		values["kit"] = row["kit"]
		values["pendingVersion"] = map[string]any{"kit": kit, "contentHash": hash, "at": revisionText(w.nowUTC())}
		if syncOf(row).pkg == "" {
			// A kit a person made before any package: what waits says where it
			// is from, and nothing was synced.
			values["packageSource"] = packageSync{pkg: pkg, path: packageKitPath}.object()
		}
	}
	return outcome, w.writeBrandKit(ctx, mutation, values)
}

// TemplateForPackage reads the template an organization's package sync made
// from one package file, or reports false when there is none the caller can
// see: its revision, lifecycle, composition, sync record and waiting version,
// and none of its content.
func (s *Store) TemplateForPackage(ctx context.Context, accountID, pkg, path string) (map[string]any, bool, error) {
	rows, err := s.rows(ctx, call("query", "templateForPackage", arg{"accountId", accountID}, arg{"package", pkg}, arg{"path", path}))
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	return rows[0], true, nil
}

// handleUsePackageVersion implements integration.campaigns.usePackageVersion.
func (w *Worker) handleUsePackageVersion(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return w.actOnPackageVersion(ctx, args, true)
}

// handleDismissPackageVersion implements
// integration.campaigns.dismissPackageVersion.
func (w *Worker) handleDismissPackageVersion(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return w.actOnPackageVersion(ctx, args, false)
}

// actOnPackageVersion uses or dismisses what waits on a template (templateId)
// or on the organization's kit (accountId), and answers the new revision.
func (w *Worker) actOnPackageVersion(ctx context.Context, args map[string]any, use bool) ([]memorynodes.MemoryNode, error) {
	ctx = memql.ContextWithFreshRead(ctx)
	templateID, accountID := bare(strings.TrimSpace(argString(args, "templateId"))), bare(strings.TrimSpace(argString(args, "accountId")))
	expected := argString(args, "expectedRevision")
	if callerUserID(ctx) == "" || (templateID == "") == (accountID == "") || expected == "" {
		return nil, errChoosePackageVersion
	}
	var (
		revision time.Time
		err      error
	)
	if templateID != "" {
		revision, err = w.actOnTemplateVersion(ctx, templateID, expected, use)
	} else {
		revision, err = w.actOnKitVersion(ctx, accountID, expected, use)
	}
	if err != nil {
		return nil, err
	}
	kind := "campaignPackageVersionUsed"
	if !use {
		kind = "campaignPackageVersionDismissed"
	}
	return resultNode(kind, map[string]any{"revision": revisionText(revision)})
}

// actOnTemplateVersion uses or dismisses what waits on a template. What costs
// nothing comes first (the template, its organization, the permission), then
// the render of the version to use, then, under the template's gate, the row
// as it is now, held to the revision the person read.
func (w *Worker) actOnTemplateVersion(ctx context.Context, templateID, expected string, use bool) (time.Time, error) {
	if !templateIDPattern.MatchString(templateID) {
		return time.Time{}, errChoosePackageVersion
	}
	if w.templateGate == nil {
		return time.Time{}, errTemplateGateUnavailable
	}
	rows, err := w.store.rows(ctx, call("query", "templateById", arg{"templateId", templateID}))
	if err != nil {
		return time.Time{}, err
	}
	if len(rows) == 0 {
		return time.Time{}, errPackageTemplateGone
	}
	accountID := bare(str(rows[0], "accountId"))
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return time.Time{}, err
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return time.Time{}, errTemplateNeedsWrite
	}
	waiting, ok := waitingOf(rows[0])
	if !ok {
		return time.Time{}, errNothingWaiting
	}
	var rendered *renderedTemplate
	if use {
		encoded, err := encodeDocument(waiting.document)
		var doc emaildoc.Document
		if err == nil && waiting.document != nil {
			doc, err = emaildoc.Parse(encoded)
		} else if err == nil {
			err = errSeedNoDocument
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("the waiting version can't be read: %w", err)
		}
		name := waiting.name
		if strings.TrimSpace(name) == "" {
			name = str(rows[0], "name")
		}
		if !validPurpose(waiting.purpose, false) {
			return time.Time{}, fmt.Errorf("the waiting version can't be read: %w", errSeedPurpose)
		}
		// Judged by the purpose the template will have, so what a ready template
		// takes is sendable as the message it then is: the version's, when its
		// file named one (the render carries it into the write below), else the
		// template's own, as a person's save that names none is (template.go,
		// renderInSlot), and then the template keeps it. The template's purpose is
		// the one of the revision read: a change of purpose moves the revision,
		// which the write below is refused on.
		if rendered, err = w.renderTemplate(ctx, templateRequest{templateID: templateID, accountID: accountID, name: name, action: "save", document: doc, purpose: waiting.purpose, storedPurpose: str(rows[0], "purpose")}); err != nil {
			return time.Time{}, err
		}
	}

	release, err := w.lockTemplate(ctx, templateID)
	if err != nil {
		return time.Time{}, err
	}
	defer release()
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return time.Time{}, err
	}
	if rows, err = w.store.rows(ctx, call("query", "templateById", arg{"templateId", templateID})); err != nil {
		return time.Time{}, err
	}
	if len(rows) == 0 {
		return time.Time{}, errPackageTemplateGone
	}
	row := rows[0]
	if !sameOrganization(accountID, str(row, "accountId")) {
		return time.Time{}, errTemplateOrgMoved
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return time.Time{}, errTemplateNeedsWrite
	}
	prior := templateTime(row["createdAt"])
	if prior.IsZero() {
		return time.Time{}, errTemplateNoRevision
	}
	if wanted, err := time.Parse(time.RFC3339Nano, expected); err != nil || !prior.Equal(wanted) {
		return time.Time{}, errTemplateChanged
	}
	now, ok := waitingOf(row)
	if !ok {
		return time.Time{}, errNothingWaiting
	}
	if now.hash != waiting.hash {
		return time.Time{}, errTemplateChanged
	}
	revision := w.templateRevision(prior)
	sync := syncOf(row)
	sync.contentHash = now.hash
	var content templateContent
	if use {
		// A ready template sends what it holds, so it takes a version only when
		// nothing keeps that version from being sent, as publishing it would:
		// publishCheck, the one rule both ask (an issue under the purpose the
		// template will have, or a merge tag no send fills in). A ready template
		// whose version changes its purpose stays ready, as a publish that names
		// a purpose leaves it.
		if str(row, "status") == templateStatus["publish"] {
			if err := publishCheck(rendered.content, rendered.issues); err != nil {
				return time.Time{}, err
			}
		}
		content = rendered.content
		if content.sourceArtifactID == "" {
			content.sourceArtifactID = bare(str(row, "sourceArtifactId"))
		}
		// Use it is a person's save of the version: the composition stays, and
		// one that failed is ended (template.go).
		if content.composition, _, err = w.compositionAPersonKeeps(row); err != nil {
			return time.Time{}, err
		}
		sync.syncedRevision = revisionText(revision)
	} else {
		// Dismiss changes no content: the template is written back as it is,
		// and the sync's revision stays, since what it holds is what it held.
		content = storedTemplate(row)
		if content.composition, err = compositionKeptInStep(content.composition, prior, revision); err != nil {
			return time.Time{}, err
		}
	}
	values := content.values(templateID, revision)
	values["status"] = str(row, "status")
	values["packageSource"] = sync.object()
	values["pendingVersion"] = noneWaiting()
	if err := w.writeTemplate(ctx, "updateTemplate", values); err != nil {
		return time.Time{}, err
	}
	return revision, nil
}

// actOnKitVersion uses or dismisses what waits on the organization's kit, as
// actOnTemplateVersion does for a template, under the brand gate.
func (w *Worker) actOnKitVersion(ctx context.Context, accountID, expected string, use bool) (time.Time, error) {
	if w.brandGate == nil {
		return time.Time{}, errBrandGateUnavailable
	}
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return time.Time{}, err
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return time.Time{}, errBrandNeedsWrite
	}
	row, found, err := w.store.BrandKitForAccount(ctx, accountID)
	if err != nil {
		return time.Time{}, err
	}
	waiting, ok := waitingOf(row)
	if !found || !ok {
		return time.Time{}, errNothingWaitingOnKit
	}
	var kit map[string]any
	if use {
		raw, err := plainJSON(waiting.kit)
		var parsed emaildoc.BrandKit
		if err == nil && waiting.kit != nil {
			parsed, err = parseKit(raw)
		} else if err == nil {
			err = errSeedNoKit
		}
		if err == nil {
			kit, err = kitObject(parsed)
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("the waiting brand kit can't be read: %w", err)
		}
	}

	release, err := w.lockBrand(ctx, accountID)
	if err != nil {
		return time.Time{}, err
	}
	defer release()
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return time.Time{}, err
	}
	if row, found, err = w.store.BrandKitForAccount(ctx, accountID); err != nil {
		return time.Time{}, err
	}
	if !found {
		return time.Time{}, errNothingWaitingOnKit
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return time.Time{}, errBrandNeedsWrite
	}
	prior := templateTime(row["createdAt"])
	if prior.IsZero() {
		return time.Time{}, errBrandNoRevision
	}
	if wanted, err := time.Parse(time.RFC3339Nano, expected); err != nil || !prior.Equal(wanted) {
		return time.Time{}, errBrandKitChanged
	}
	now, ok := waitingOf(row)
	if !ok {
		return time.Time{}, errNothingWaitingOnKit
	}
	if now.hash != waiting.hash {
		return time.Time{}, errBrandKitChanged
	}
	revision := w.templateRevision(prior)
	sync := syncOf(row)
	sync.contentHash = now.hash
	if sync.path == "" {
		sync.path = packageKitPath
	}
	values := map[string]any{"brandKitId": brandKitID(accountID), "versionTime": revisionText(revision), "pendingVersion": noneWaiting()}
	if use {
		values["kit"] = kit
		sync.syncedRevision = revisionText(revision)
	} else {
		values["kit"] = row["kit"]
	}
	values["packageSource"] = sync.object()
	if err := w.writeBrandKit(ctx, "updateBrandKit", values); err != nil {
		return time.Time{}, err
	}
	return revision, nil
}
