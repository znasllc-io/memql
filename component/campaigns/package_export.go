package campaigns

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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

// package_export.go -- email as code, the other way (campaignExportEmail): an
// organization's templates and brand kit written as the files of a package's
// email/ folder, for a person to review and commit. package_seed.go brings the
// same files back on a deploy.
//
// # What it writes
//
// email/templates/<slug>.email.json for each template, with its pictures under
// email/templates/<slug>/, and email/brand.json with its pictures under
// email/brand/ (emaildoc.WritePackageTemplate and WritePackageKit). Every path
// in the answer starts with email/, the folder at a package's root, so a
// client writes each one where the package keeps it; the ZIP holds the same
// paths. An organization with no brand kit has no brand.json to write.
//
// Every template file names the template's purpose (owner's decision
// 2026-11-28): the one it has, and marketing for one that has none, which is
// what none reads as. A file is then what its template is for wherever it is
// deployed, and a template seeded into another organization keeps its purpose.
//
// # Which templates, under which files
//
// The ones named, in the order named, or every one of the organization that
// is not archived, oldest first. A template keeps the file it was synced from
// in this package (its packageSource.path), so exporting again writes the same
// file. One with none takes a slug made from its name (slugFromName), kept
// unique in the package with -2, -3: against the files this export writes and
// the files the package already syncs (templateForPackage), so a template
// exported alone never takes another template's file. A template or kit
// another package syncs is refused: its file is that package's, and moving it
// here would make the other package's next deploy create it again.
//
// # The sync stamp
//
// Each template and the kit exported records the file it now is,
// packageSource {package, path, contentHash, syncedRevision}, with the hash of
// what was written, so the deploy that brings the same files back finds them
// unchanged (TestExportThenSeedChangesNothing).
//
// syncedRevision is the revision the export READ, not the one its stamp
// writes. A row counts as untouched since its sync only while its revision is
// the synced one (package_seed.go, rule 5), and the stamp is a version of its
// own, so an exported template is never updated in place by a later file: the
// package's next, different version WAITS for Use it. That is the safe answer
// for work a person made outside the package, and the case it protects is
// real: an export is not a commit, and a file left uncommitted means the
// package still carries an OLDER version of the template, which must not
// replace the person's. Use it is what makes such a template follow its file
// again (it records its own revision as the synced one).
//
// A stamp is revision-checked under the template's gate (the brand gate for the
// kit): a row saved between the export's read and its stamp is refused rather
// than stamped with the hash of content it no longer holds, because that stamp
// would record a sync that never happened. A row already stamped with the file
// written is left as it is, so exporting again writes no version. Nothing that
// waits is touched (the stamp does not name pendingVersion), and a composition
// in step with the template stays in step, as for Dismiss.
//
// The stamps are written only once every file is written within the answer's
// limit, so an export refused for a picture or for its size stamps nothing. An
// export refused part way through its stamps leaves each stamped row a true
// record of the file written for it, and a later different file waits on it.
//
// # Who may
//
// An active organization and permission to write its templates, because each
// export stamps the rows it writes. Library pictures are read as the caller,
// one the caller cannot read refuses the export by the template's name and the
// picture, and none is ever left out of a file, which would be another email.

// emailFolder is the folder at a package's root its email files sit in.
const emailFolder = "email/"

// maxExportAnswerBytes bounds one export's answer: its files as the base64 a
// client is sent, or the ZIP's. A variable so a test can reach it.
var maxExportAnswerBytes = 32 << 20

var (
	errExportOrganization = errors.New("choose the organization to export, while signed in")
	errExportTemplates    = errors.New("choose the templates to export by their ids")
	errExportNeedsWrite   = errors.New("exporting emails needs permission to write templates in this organization: each template exported records the file it is")
	errExportTooMany      = fmt.Errorf("a package carries at most %d templates; choose the templates to export", emaildoc.MaxPackageTemplates)
	errExportTooLarge     = errors.New("Too much to export at once. Export templates one at a time.")
	errExportChanged      = errors.New("a template changed while it was exported; export again")
	errExportKitChanged   = errors.New("the brand changed while it was exported; export again")
	errExportTemplateGone = errors.New("a template you chose can't be found")
	errExportNoSlug       = errors.New("every file name made from this template's name is taken in the package; rename the template")
)

// validPackageName says whether pkg names a package as a sync record keeps it:
// 1 to maxPackageNameChars characters on one line.
func validPackageName(pkg string) bool {
	return strings.TrimSpace(pkg) != "" && utf8.RuneCountInString(pkg) <= maxPackageNameChars && strings.IndexFunc(pkg, unicode.IsControl) < 0
}

// exportIDs reads templateIds: absent or empty is every template, otherwise
// template ids, each once, in the order given.
func exportIDs(v any) ([]string, bool) {
	var list []any
	switch items := v.(type) {
	case nil:
		return nil, true
	case []string:
		for _, s := range items {
			list = append(list, s)
		}
	default:
		var ok bool
		if list, ok = anyList(v); !ok {
			return nil, false
		}
	}
	ids, seen := make([]string, 0, len(list)), map[string]bool{}
	for _, item := range list {
		s, ok := item.(string)
		id := bare(strings.TrimSpace(s))
		if !ok || !templateIDPattern.MatchString(id) {
			return nil, false
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, true
}

// slugFromName is the slug a template with no file of its own is named for:
// its name in lowercase letters and digits, every other run of characters one
// dash, at most 80 characters, and "email" when nothing is left.
func slugFromName(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	if slug := clipSlug(b.String(), 80); slug != "" {
		return slug
	}
	return "email"
}

// clipSlug cuts a slug to at most n characters, with no dash at either end.
func clipSlug(slug string, n int) string {
	if len(slug) > n {
		slug = slug[:n]
	}
	return strings.Trim(slug, "-")
}

func templateFilePath(slug string) string { return "templates/" + slug + ".email.json" }

func slugOfPath(path string) string {
	return strings.TrimSuffix(strings.TrimPrefix(path, "templates/"), ".email.json")
}

// emailExport is one export as it is built: the files written so far, their
// size as an answer, and what each row's stamp will record.
type emailExport struct {
	w              *Worker
	accountID, pkg string
	files          []exportFile
	size           int
	taken          map[string]string // file path -> the template written to it
	templates      []exportedRow
	kit            *exportedRow
}

type exportFile struct {
	path string // under email/
	data []byte
}

// exportedRow is a row written as a file: the file, the hash it has, and the
// row as the export read it.
type exportedRow struct {
	id, path, hash string
	revision       time.Time
	sync           packageSync
}

// handleExportEmail implements integration.campaigns.exportEmail.
func (w *Worker) handleExportEmail(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ctx = memql.ContextWithFreshRead(ctx)
	accountID, pkg := bare(strings.TrimSpace(argString(args, "accountId"))), argString(args, "package")
	if accountID == "" || callerUserID(ctx) == "" {
		return nil, errExportOrganization
	}
	if !validPackageName(pkg) {
		return nil, errSeedPackage
	}
	ids, ok := exportIDs(args["templateIds"])
	if !ok {
		return nil, errExportTemplates
	}
	withKit, asZip := args["brandKit"] == true, args["asZip"] == true
	if w.templateGate == nil {
		return nil, errTemplateGateUnavailable
	}
	if withKit && w.brandGate == nil {
		return nil, errBrandGateUnavailable
	}
	if err := w.requireOrganization(ctx, accountID); err != nil {
		return nil, err
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return nil, errExportNeedsWrite
	}
	if len(ids) == 0 {
		var err error
		if ids, err = w.exportableTemplates(ctx, accountID); err != nil {
			return nil, err
		}
	}
	if len(ids) > emaildoc.MaxPackageTemplates {
		return nil, errExportTooMany
	}

	ex := &emailExport{w: w, accountID: accountID, pkg: pkg, taken: map[string]string{}}
	if err := ex.write(ctx, ids, withKit); err != nil {
		return nil, err
	}
	answer, err := ex.answer(asZip, w.nowUTC())
	if err != nil {
		return nil, err
	}
	for _, t := range ex.templates {
		if err := w.stampExportedTemplate(ctx, accountID, pkg, t); err != nil {
			return nil, err
		}
	}
	if ex.kit != nil {
		if err := w.stampExportedKit(ctx, accountID, pkg, *ex.kit); err != nil {
			return nil, err
		}
	}
	return resultNode("campaignEmailExported", answer)
}

// exportableTemplates is every template of the organization that is not
// archived, oldest first, read a page at a time. A template saved while the
// pages are read moves to the end and is met again, so it is counted once.
func (w *Worker) exportableTemplates(ctx context.Context, accountID string) ([]string, error) {
	var ids []string
	status := map[string]string{}
	cursor := ""
	for {
		rows, next, err := w.store.rowsPage(ctx, cursor, call("query", "templatesForAccount", arg{"accountId", accountID}))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			id := bare(str(row, "id"))
			if _, met := status[id]; !met {
				ids = append(ids, id)
			}
			status[id] = str(row, "status")
		}
		if len(rows) == 0 || next == "" || next == cursor {
			break
		}
		cursor = next
	}
	kept := ids[:0]
	for _, id := range ids {
		if status[id] != templateStatus["archive"] {
			kept = append(kept, id)
		}
	}
	return kept, nil
}

// write writes every file of the export, holding one render slot: Library
// pictures are read here, and reading them costs what a render's do.
func (ex *emailExport) write(ctx context.Context, ids []string, withKit bool) error {
	release, err := acquireRenderSlot(ctx)
	if err != nil {
		if errors.Is(err, errPreviewBusy) {
			err = errTemplateSaveBusy
		}
		return err
	}
	defer release()
	for _, id := range ids {
		if err := ex.addTemplate(ctx, id); err != nil {
			return err
		}
	}
	if withKit {
		return ex.addKit(ctx)
	}
	return nil
}

// addTemplate writes one template's file and pictures.
func (ex *emailExport) addTemplate(ctx context.Context, id string) error {
	rows, err := ex.w.store.rows(ctx, call("query", "templateById", arg{"templateId", id}))
	if err != nil {
		return err
	}
	if len(rows) == 0 || !sameOrganization(ex.accountID, str(rows[0], "accountId")) {
		return errExportTemplateGone
	}
	row := rows[0]
	name := str(row, "name")
	path, err := ex.pathFor(ctx, row)
	if err != nil {
		return err
	}
	doc, err := storedDocument(row)
	if err != nil {
		return fmt.Errorf("%s: the email can't be read: %w", name, err)
	}
	fileJSON, pictures, hash, err := emaildoc.WritePackageTemplate(slugOfPath(path), name, purposeOf(str(row, "purpose")), doc, ex.libraryPicture(ctx))
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := ex.add(path, fileJSON, pictures); err != nil {
		return err
	}
	ex.templates = append(ex.templates, exportedRow{id: bare(str(row, "id")), path: path, hash: hash, revision: templateTime(row["createdAt"]), sync: syncOf(row)})
	return nil
}

// pathFor is the file a template is in this package (see the header).
func (ex *emailExport) pathFor(ctx context.Context, row map[string]any) (string, error) {
	id, name, sync := bare(str(row, "id")), str(row, "name"), syncOf(row)
	if sync.pkg != "" && sync.pkg != ex.pkg {
		return "", fmt.Errorf("%s is synced from the package %q; export it to that package", name, sync.pkg)
	}
	if sync.pkg == ex.pkg && packageTemplatePathPattern.MatchString(sync.path) && len(slugOfPath(sync.path)) <= 80 {
		if other, taken := ex.taken[sync.path]; taken && other != id {
			return "", fmt.Errorf("%s and another template are both synced to %s; archive one of them", name, sync.path)
		}
		ex.taken[sync.path] = id
		return sync.path, nil
	}
	base := slugFromName(name)
	for n := 1; n <= emaildoc.MaxPackageTemplates+1; n++ {
		slug := base
		if n > 1 {
			suffix := fmt.Sprintf("-%d", n)
			slug = clipSlug(base, 80-len(suffix)) + suffix
		}
		path := templateFilePath(slug)
		if _, taken := ex.taken[path]; taken {
			continue
		}
		holder, found, err := ex.w.store.TemplateForPackage(ctx, ex.accountID, ex.pkg, path)
		if err != nil {
			return "", err
		}
		if found && bare(str(holder, "id")) != id {
			continue
		}
		ex.taken[path] = id
		return path, nil
	}
	return "", fmt.Errorf("%s: %w", name, errExportNoSlug)
}

// libraryPicture reads a Library picture a template names as the caller, as a
// render does. Any other picture is embedded, and the writer decodes it itself.
func (ex *emailExport) libraryPicture(ctx context.Context) func(src string) ([]byte, string, error) {
	return func(src string) ([]byte, string, error) {
		id, ok := strings.CutPrefix(src, "artifact:")
		if !ok {
			return nil, "", errors.New("is not a picture a package file can hold")
		}
		image, err := artifactImages{ex.w}.ResolveImage(ctx, id)
		if err != nil {
			return nil, "", err
		}
		return image.Data, image.MIMEType, nil
	}
}

// addKit writes brand.json and its pictures. An organization with no kit has
// none to write.
func (ex *emailExport) addKit(ctx context.Context) error {
	row, found, err := ex.w.store.BrandKitForAccount(ctx, ex.accountID)
	if err != nil || !found {
		return err
	}
	sync := syncOf(row)
	if sync.pkg != "" && sync.pkg != ex.pkg {
		return fmt.Errorf("the brand kit is synced from the package %q; export it to that package", sync.pkg)
	}
	raw, err := plainJSON(row["kit"])
	if err != nil {
		return fmt.Errorf("the brand kit can't be read: %w", err)
	}
	kit, err := parseKit(raw)
	if err != nil {
		return fmt.Errorf("the brand kit can't be read: %w", err)
	}
	fileJSON, pictures, hash, err := emaildoc.WritePackageKit(kit)
	if err != nil {
		return fmt.Errorf("the brand kit: %w", err)
	}
	if err := ex.add(packageKitPath, fileJSON, pictures); err != nil {
		return err
	}
	ex.kit = &exportedRow{path: packageKitPath, hash: hash, revision: templateTime(row["createdAt"]), sync: sync}
	return nil
}

// add keeps a file and its pictures, refusing an answer past the limit as soon
// as it is past it.
func (ex *emailExport) add(path string, data []byte, pictures []emaildoc.PackagePicture) error {
	files := make([]exportFile, 0, 1+len(pictures))
	files = append(files, exportFile{path: emailFolder + path, data: data})
	for _, p := range pictures {
		files = append(files, exportFile{path: emailFolder + p.Path, data: p.Bytes})
	}
	for _, f := range files {
		if ex.size += base64.StdEncoding.EncodedLen(len(f.data)); ex.size > maxExportAnswerBytes {
			return errExportTooLarge
		}
	}
	ex.files = append(ex.files, files...)
	return nil
}

// answer is the export's answer, in path order: the files, or one ZIP of them.
func (ex *emailExport) answer(asZip bool, now time.Time) (map[string]any, error) {
	sort.Slice(ex.files, func(i, j int) bool { return ex.files[i].path < ex.files[j].path })
	if !asZip {
		list := make([]map[string]any, 0, len(ex.files))
		for _, f := range ex.files {
			list = append(list, map[string]any{"path": f.path, "base64": base64.StdEncoding.EncodeToString(f.data)})
		}
		return map[string]any{"files": list}, nil
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range ex.files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.path, Method: zip.Deflate, Modified: now})
		if err != nil {
			return nil, fmt.Errorf("export: %w", err)
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, fmt.Errorf("export: %w", err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("export: %w", err)
	}
	if base64.StdEncoding.EncodedLen(buf.Len()) > maxExportAnswerBytes {
		return nil, errExportTooLarge
	}
	return map[string]any{"zip": base64.StdEncoding.EncodeToString(buf.Bytes())}, nil
}

// stampExportedTemplate records on a template the file it was written as (see
// the header), under its gate, on the revision the export read.
func (w *Worker) stampExportedTemplate(ctx context.Context, accountID, pkg string, t exportedRow) error {
	release, err := w.lockTemplate(ctx, t.id)
	if err != nil {
		return err
	}
	defer release()
	rows, err := w.store.rows(ctx, call("query", "templateById", arg{"templateId", t.id}))
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errExportTemplateGone
	}
	row := rows[0]
	prior := templateTime(row["createdAt"])
	if prior.IsZero() || !prior.Equal(t.revision) {
		return errExportChanged
	}
	if !sameOrganization(accountID, str(row, "accountId")) {
		return errTemplateOrgMoved
	}
	if now := syncOf(row); now.pkg == pkg && now.path == t.path && now.contentHash == t.hash {
		return nil // already the file written
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return errExportNeedsWrite
	}
	revision := w.templateRevision(prior)
	content := storedTemplate(row)
	if content.composition, err = compositionKeptInStep(content.composition, prior, revision); err != nil {
		return err
	}
	values := content.values(t.id, revision)
	values["status"] = str(row, "status")
	values["packageSource"] = syncedAt(pkg, t.path, t.hash, prior).object()
	return w.writeTemplate(ctx, "updateTemplate", values)
}

// stampExportedKit is stampExportedTemplate for the kit, under the brand gate.
func (w *Worker) stampExportedKit(ctx context.Context, accountID, pkg string, k exportedRow) error {
	release, err := w.lockBrand(ctx, accountID)
	if err != nil {
		return err
	}
	defer release()
	row, found, err := w.store.BrandKitForAccount(ctx, accountID)
	if err != nil {
		return err
	}
	prior := templateTime(row["createdAt"])
	if !found || prior.IsZero() || !prior.Equal(k.revision) {
		return errExportKitChanged
	}
	if now := syncOf(row); now.pkg == pkg && now.path == k.path && now.contentHash == k.hash {
		return nil
	}
	if !w.store.engine.OrganizationCapable(ctx, accountID, auth.VerbUpdate, auth.ResourceData) {
		return errExportNeedsWrite
	}
	revision := w.templateRevision(prior)
	return w.writeBrandKit(ctx, "updateBrandKit", map[string]any{
		"brandKitId": brandKitID(accountID), "kit": row["kit"], "versionTime": revisionText(revision),
		"packageSource": syncedAt(pkg, k.path, k.hash, prior).object(),
	})
}
