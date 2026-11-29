# Email as code: templates and a brand kit in a product repository

- **Date:** 2026-11-05
- **Status:** built (2026-11-26) on `main`'s base: the plan's tasks 1 to 3 ported from `feat/email-as-code`, 4 to 9 built after, and the plan deleted as shipped. Designed by the controller under the owner's standing direction ("just get it done end to end"), from the decisions the owner took on 2026-11-04 in the email program's brainstorm. The owner reviews it with the build. Where the build differs from this design, [Planning revisions](#planning-revisions) says so and why.
- **Program:** the Fylo email program, sub-project **D** of four. A, composing an email from a layout, is `2026-11-04-email-composition-design.md`. B carries Fylo's eleven emails to production. C is the OS's create-template wait and autosave.
- **Builds on:** A (layouts, brand kits, templates with a composition), packages and deployables (`docs/public/operate/packages.md`), and the existing `campaigns` package section (sending setup, exported for review and commit).
- **Deadline context:** Fylo's engagement closes 2026-11-20. D ships beside A, so B can carry the eleven emails through it.

## In plain terms

- A product repository holds its organization's emails as files. Each template is one `*.email.json` with its pictures beside it, and the brand kit is `brand.json` with its pictures, all under `email/`.
- **Deploying the package seeds them into the package's organization.**
  - A template the organization doesn't have yet arrives as a draft.
  - A draft nobody has touched since the last deploy is updated in place.
  - **Nothing a person changed is ever overwritten.** When the repository has a newer version of a template someone edited, or of one that is ready and sending, the new version **waits** on the template. Sends keep using what is there until a person chooses **Use it** or **Dismiss**.
- **Exporting goes the other way.**
  - VS Code writes a template, or the brand kit, into the open package's `email/` folder.
  - The OS downloads the organization's whole `email/` folder as a ZIP.
  - The person reviews the files and commits them, as with the package's sending setup today.
- Nothing is ever deleted by a deploy, and nothing is published by one.

## Decisions

| Question | Decision | Why |
|---|---|---|
| Where emails live | `email/` at the package root, discovered like `dsl/`, with no manifest entry | A product's repository is its whole surface (memql-project). A directory with known content needs no declaration |
| Which organization | The package's own organization (`v1:platform:package.accountId`, which each deployment copies) | It already ties every deployment. The manifest's organization labels grant nothing by design |
| When seeding runs | A new deploy stage, **after the DSL rolls and before publishing**, skipped when nothing under `email/` changed | Templates may use the newest DSL. A seed problem must not undo a site that deployed |
| Who it runs as | The deploy's actor: the person who confirmed it, or the package owner on an auto-deploy. It runs through the same campaigns builtins a person uses, with the same organization checks | No second authorization path. Deploying a DSL package already needs owner or developer |
| Never overwrite | Each template row records what it was last synced from. A change that would overwrite a person's edit, or a ready template, becomes a **waiting version** | The owner's rule: the live template keeps sending while a newer draft waits |
| Pictures in files | Files beside the JSON, referenced as `file:<path>` relative to `email/`. Seeding inlines them as embedded pictures (`data:`). Export writes them back out as files | Library files are per cluster and per person. An embedded picture travels with the row, and a sent email embeds its pictures anyway |
| Deleting | Never. A file removed from the repository leaves its template alone | Deletion from a deploy is irreversible and surprising |
| Invalid files | Reported by analysis and skipped by the seed with a sentence. Not fatal to the package | A broken email file must not block a storefront fix |

## 1. The files

```
email/
  brand.json                     the organization's brand kit
  brand/<picture>                its pictures: logo, versions, signature, icons
  templates/<slug>.email.json    one template each
  templates/<slug>/<picture>     that template's pictures
```

- **`<slug>`** is lowercase letters, digits and dashes, 1 to 80 characters. It names the file, never the template: the template's name is inside the JSON.
- **A template file** is an A document (`emaildoc`, layout or custom mode), plus a top-level `"name"`, the template's name, and optionally a top-level `"purpose"`, `"marketing"` or `"transactional"`, the template's purpose (added 2026-11-28 by the owner's decision; see [Planning revisions](#planning-revisions)). Any other purpose leaves the file out, with a sentence. Every picture is `file:<path>`, where the path is relative to `email/` (`file:templates/welcome-1/hero.png`), names a file in the tree, and contains no `..`. An `artifact:` reference is refused in a file, because it means nothing on another cluster. A `data:` picture is allowed, but export never writes one.
- **`brand.json`** is an A brand kit, with each picture as `file:<path>` (`file:brand/logo.png`).
- **The limits are A's:**
  - a picture is a PNG, JPEG or GIF of at most 1 MiB;
  - at most 8 pictures per template;
  - a document of at most 2 MiB with its pictures inlined;
  - the kit's own picture limits;
  - at most 200 templates per package.
- **The file's content hash** is the sha256 of its bytes with every picture inlined, its name and its purpose included, so a changed picture counts as a change, and so does a changed purpose. A file that names no purpose hashes exactly as it did before a file could name one.

## 2. Analysis

Analysis (`Analyze`) reads `email/` from the snapshot when it exists, and reports:
- how many templates there are, and whether there is a kit;
- every problem, one sentence each, naming the file: unreadable JSON, an unknown layout, a missing or oversize picture, a bad slug, an `artifact:` picture, or over the limits.

These problems are **reported, not fatal**. The confirm step shows: "Emails: 11 templates and a brand kit for Fylo. 1 file will be skipped: email/templates/x.email.json: the picture file:templates/x/a.png is not in the package."

## 3. The seed stage

`seeding_email` runs after `rolling` and before `publishing`. It does nothing when the package has no `email/`, or when no file's content hash differs from what the organization already recorded. That check reads the template rows' sync records and the kit's, never the file bytes alone.

**For each valid template file, in path order:**
1. **Find the row.** Look up the organization's template for `(package, path)` (`templateForPackage`, newest first). The row id of a new one is derived as `sourceTemplateID` already does: `sha256(account, "package:" + package + ":" + path)`.
2. **None:** create it as a **draft** through `campaignSaveTemplate`, with the file's name, document and purpose when it names one. Record `packageSource = {package, path, contentHash, syncedRevision}`.
3. **Unchanged:** `contentHash` equals the row's `packageSource.contentHash`, or the hash of a version already waiting. Do nothing.
4. **Archived:** do nothing, and report it.
5. **A draft nobody changed since the last sync:** `revision == packageSource.syncedRevision`. Update it in place, still a draft, with the file's purpose when it names one, and record the new sync.
6. **Anything else** (edited since the sync, or ready): leave the row's document and purpose alone. Set `pendingVersion = {document, name, purpose, contentHash, at}` (purpose only when the file names one), and report "waiting".

A file that names no purpose leaves the template's purpose as it is: a template it creates has none, which reads as marketing.

**The brand kit** follows the same rules on the organization's newest kit row:
- no kit: create one;
- the kit unchanged since the last sync: save the new one;
- otherwise: set the waiting version on the newest kit row.

**What the stage reports.** It gives one line per file in the deployment's notes, using the existing warnings: created, updated, waiting, archived and skipped, or not changed (counted, not listed). A failed save, for example when the deployer may not write the organization's templates, is a warning with the sentence. The stage never fails the deploy and never rolls anything back. Its writes are rows, so re-running a deploy repeats only what is still different.

## 4. Waiting versions

A template, or a kit, with a `pendingVersion` shows it where the person works:
- **The OS template page:** a quiet `Notice` above the preview reads "A newer version from the package is waiting." The ActionBar offers **Use it** and **Dismiss**. The list row's state stays as it is: no chips, no badges.
- **The VS Code editor:** the same sentence once, with **Use it** and **Dismiss** acts on the bar.
- **The OS Brand page:** the same `Notice` and acts.

Two builtins act on it, each with the template's or kit's revision check and the same organization write permission as saving:
- **`campaignUsePackageVersion {templateId | accountId+kit}`** makes the waiting version current. For a template, the document and name are replaced, and the purpose when the version names one, and the status stays as it was, so a ready template sends the new version from then on. On a ready template it is refused wherever publishing that version would be, judged under the purpose the template will have. The sync record is updated and the waiting version is cleared.
- **`campaignDismissPackageVersion {...}`** records the waiting version's hash as seen, so the same file version is never offered again, and clears it.

A person's own save carries `packageSource` and `pendingVersion` forward unchanged, as A's composition is carried. A composition writing into a template never touches them.

## 5. Export

- **`campaignExportEmail {accountId, templateIds?, brandKit?, package}`** answers with the files of an `email/` tree, as `[{path, bytes}]`. That is the chosen templates (all non-archived when none are named) and the kit when asked.
- **Pictures:**
  - `artifact:` pictures are read as the caller, and `data:` pictures are decoded.
  - Each is written to `templates/<slug>/` (or `brand/`), named by its role and a short hash, and referenced as `file:<path>`.
  - A picture the caller can't read is refused by name.
- **Slugs.** A template's slug is its recorded `packageSource.path` when it has one. Otherwise the slug comes from its name, kept unique within the package.
- **Purpose.** Every template file names the template's purpose: the one it has, and `"marketing"` for one that has none, which is what none reads as.
- **Sync stamp.** Export stamps each exported row's `packageSource` with the content hash it wrote and its current revision. So the deploy that follows, carrying the same files, does nothing. Edited files arrive as a change by the rules above.
- **VS Code:** an **Export to the package** command in the email editor and the Brand page. It writes the files into the workspace folder that holds `memql-package.yaml`, after showing which files it will write, and reports where it wrote them. It never commits.
- **OS:** Email, Settings, Package gains **Export emails**, which downloads `email.zip` of the organization's whole tree for review and commit, beside the existing manifest export.

## 6. Engine changes by area

| Area | Change |
|---|---|
| `component/compose/emaildoc` | The `file:` picture form for package files: resolve and inline (`InlinePackagePictures`) and the reverse for export. The content hash |
| `dsl/campaigns` | `template.packageSource`, `template.pendingVersion`, `brandKit.packageSource`, `brandKit.pendingVersion`. `templateForPackage`. The three builtins. Carry-forward on save |
| `component/campaigns` | Seed one file (create, update, pending), use, dismiss and export. The carry-forward in `changeTemplate` and the kit save |
| `component/packages` | Analysis of `email/`, and the `seeding_email` stage with its notes |
| `editors/productivity` | Export to the package. The waiting-version sentence and acts. Opening a package's template file |
| `clients/os` | Export emails in Settings, Package. The waiting-version Notice and acts on the template page and the Brand page |
| docs | `packages.md`: the `email/` directory and its stage. `campaign-sending.md`: email as code, export, waiting versions |

## 7. Testing and acceptance

- **Unit tests:** the `file:` form (resolve, refuse `..`, refuse `artifact:`, sizes); the hash; slugs; the export and seed round trip being byte-stable.
- **Seed rules, on the DB lane:** created as a draft; unchanged does nothing; an untouched draft is updated; an edited draft waits; a ready template waits and keeps sending; an archived one is skipped; use and dismiss; a person's save carries both fields; a removed file leaves its template alone.
- **Pipeline:** the stage runs after the roll, is skipped when nothing changed, reports its lines, and never fails the deploy.
- **Acceptance:** a scratch package on the local stack with two templates and a kit. Deploy, edit one template in the OS, change both files and deploy again. The edited one waits, the untouched one updates, and Use it makes the waiting one current.

## 8. Not in D

- deleting templates from a deploy;
- per-environment variants of an email (a second environment is a second instance);
- organization layouts as files (layouts are built in);
- journeys, audiences and senders as files;
- a diff view between a template and its waiting version (the person opens both).

## Planning revisions

What the build decided that the design did not say, or did differently, and why.

- **The export's sync stamp records the revision the export read**, not the revision its own write makes. A row counts as untouched since its sync only at the synced revision, so an exported template is never updated in place by a later file: a different version waits for Use it. An export is not a commit, and a file left uncommitted means the package still carries an older version, which must not replace the person's work. Use it is what makes such a template follow its file again. A template saved while it is exported is refused, never stamped.
- **Use it on a ready template is judged as publishing it**: under the purpose the template will have (the version's when its file names one, else the template's own), and refused for a merge tag no send fills in. `main` gained template purposes and the unknown-tag refusal on publish after this design; one rule (`publishCheck`) now serves both.
- **What the seed stage did is a line per file on the run's report** (`report.email.seeded`, recorded again after the stage), shown on the run's page: the deployment has no notes field, and the report is what a person reads about a run.
- **A run that places only candidates seeds nothing**, as it records no DSL domains: the candidate is not what anyone is served.
- **Auto-deploy's plan names whether a deploy writes templates and a brand kit, not what they say**: an edit confirms itself, a first `email/` folder or `brand.json` waits for a person.
- **The seed stage is drawn on a run's rail only for a package with emails**, so every other package's rail is unchanged.
- **The OS Brand page's notice stands under its title**, not above the preview: on a narrow window the preview sits below every group.
- **Export emails in the OS is for the package the Package section has loaded**, whose name it records, and is absent without one.
- **VS Code offers Use it and Dismiss on a template opened as itself.** On a Library file published as the template it says a version waits and to decide in the Email app, because acting there would part the file from its template. The extension has no Brand view, so it exports templates only.
- **A template file may name its purpose (owner's decision, 2026-11-28).** The design's format had none, so a template seeded into a new organization was marketing until somebody changed it, and an export dropped it; transactional emails such as order and shipping notices would have had to be switched by hand in every organization. The optional top-level `"purpose"` (`"marketing"` or `"transactional"`) is part of the content hash. It is applied with the file's content: on a template the file creates and on an untouched draft it updates. Anywhere else it waits with the version, and Use it applies it, judged by `publishCheck` under it on a ready template. A ready template whose version changes its purpose stays ready, as a publish that names a purpose leaves it. The export writes every template's purpose, marketing for one with none. A file that names none behaves exactly as before: the same bytes and hash, and the template keeps whatever purpose it has. Tests: `TestReadPackageEmailReadsAPurpose`, `TestReadPackageEmailRefusesAnUnknownPurpose`, `TestWritePackageTemplateWritesThePurpose` (emaildoc); `TestSeedNamesAPurposeOnlyWhenTheFileDoes`, `TestAFilesPurposeIsAppliedWhereItsContentIs`, `TestUseJudgesAReadyTemplateUnderTheVersionsPurpose`, `TestExportWritesThePurpose` (campaigns); `TestSeedStageSendsAFilesPurposeOnlyWhenItNamesOne` (packages).
- **VS Code opens a package's template file (owner's decision, 2026-11-29).** Before, its email editor refused every file the export wrote ("Remove "name" in Source") and its schema flagged `"name"` and `"purpose"`, since the format added `"name"`. Now a file at `email/templates/<slug>.email.json`, in a folder whose root holds `memql-package.yaml`, reads with both keys checked as a deploy checks them and kept first on every edit (`editors/productivity/src/packageEmail.ts`). The preview sends the email without them and with its `file:` pictures read from the package's folder under the deploy's limits and refusals, judged under the file's purpose. The bar says In the package with no act: publishing there would make a second template beside the one the deploy syncs. Upload writes beside the file; Choose from Files is not offered and an edit refuses `artifact:`. A file outside a package is an ordinary email. The schema is `media/package-email.schema.json`, generated from the email's. Tests: `editors/productivity/test/package-email.test.ts` and the package cases in `email-editor.test.ts` and `email-view.test.ts`. Not verified: VS Code's own matching of the `!`-excluded schema pattern, which the extension host suite does not exercise.
- **The reads that find a package's templates are the organization's.** `templateForPackage` (the seed and the export) and `templatesForAccount` (the export's list) carry no creator conjunct, as `templateForSource` and `templates` do, and are adjudicated as such in the row-authz gates (memql#5598): a deploy a colleague confirms must find the template a person exported, or it would make a second one for the same file. `TestThePackageReadsAreTheOrganizations` holds it, and a member of another organization reads none of it.
- **Testing.** The stage is tested on the packages offline harness, and the builtin it calls on the campaigns DB lane through the same call rendering, rather than by one DB test across both packages. Section 7's acceptance on a local stack was not run in the build session: the machine's local stack belonged to other sessions. It remains to be run before the first real deploy of a package with emails.

