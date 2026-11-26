# Email as Code Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A product repository's `email/` folder (templates and a brand kit, with their pictures) is seeded into the package's organization on deploy. Seeding never overwrites a person's work: a newer version waits for **Use it** or **Dismiss**. Exporting writes the files back.

**Architecture:**
- `emaildoc` learns the `file:` picture form of package files, both resolving it and writing it.
- `campaigns` owns every row change: seed, use, dismiss and export, with sync records on templates and kits.
- `packages` analyses `email/` and runs a `seeding_email` stage after the roll. That stage calls one server-only campaigns builtin, as the deploy's actor.
- The OS and VS Code show the waiting version and offer export.

**Tech Stack:** Go (engine), memQL DSL edition 2026, React/TypeScript (OS, vitest), the VS Code extension (TypeScript, node test, gallery).

**Spec:** `docs/superpowers/specs/2026-11-05-email-as-code-design.md`

## Status

- **Done, ported onto `main` from `feat/email-as-code` (2026-11-25):**
  - Task 1: `99edaaf2e` (emaildoc package files) and `6b90c6ad1` (hostile files);
  - Task 2: `4c4e125dc` (sync records, waiting versions and the builtins);
  - Task 3: `7ecc6794c` (seed, Use it and Dismiss), which also judges Use it on a ready template as publishing it (purpose and merge tags, which `main` gained after the branch).
- **Done:** Task 4 (the export, `campaignExportEmail`). Its sync stamp records the revision the export READ, so a later, different file waits for Use it rather than replacing a person's exported template (see `package_export.go`).
- **Done:** Task 5 (analysis reports `email/`, and the deploy review shows it). The plan fingerprint names whether a deploy writes templates and a brand kit, not what they say, so an automatic deploy that edits a template confirms itself and one that first brings an `email/` folder or `brand.json` waits for a person.
- **Done:** Task 6 (the `seeding_email` stage). What the stage did is a line per file on the run's report, recorded again after the stage; a run that places only candidates does not seed. The plan's `email_seed_db_test.go` was not written: the stage is tested on the offline harness (`email_seed_test.go`) and the builtin it calls on the DB lane (`component/campaigns/package_seed_db_test.go`), with the same call rendering on both sides.
- **Done:** Task 7 (MemQL OS). The brand page's notice stands under its title rather than over the preview, so a narrow window, where the preview sits below every group, still says why Use it and Dismiss are there. Export emails is offered once the Package section has loaded a package, whose name the export records.
- **Done:** Task 8 (VS Code). Use it and Dismiss are offered on a template opened as itself; a Library file published as a template says a version waits and to decide in the Email app, because acting there would part the file from its template. The extension has no Brand view, so Export to the package writes a template only.
- **Not done:** Tasks 9 and 10. Nothing seeds a package's emails yet: the seed builtin refuses every caller without internal origin, and no deploy calls it until Task 6.

## Global Constraints

- The package files sit at the root: `email/brand.json`, `email/brand/<picture>`, `email/templates/<slug>.email.json` and `email/templates/<slug>/<picture>`.
- A slug matches `^[a-z0-9]+(-[a-z0-9]+)*$`, 1 to 80 characters.
- A picture in a package file is `file:<path>`:
  - the path is relative to `email/`, has no `..`, no leading `/` and no backslash, and names a file in the tree;
  - the file is a PNG, JPEG or GIF of at most `emaildoc.MaxImageBytes`;
  - an `artifact:` picture in a package file is refused.
- A template file is an emaildoc document plus a top-level `"name"` (1 to 200 characters).
- Limits:
  - at most 8 pictures per template, and a document of at most 2 MiB once pictures are inlined;
  - at most 200 templates per package;
  - the kit's own picture limits.
- **Content hash:** `sha256` over the file's canonical document JSON with every picture inlined, as lowercase hex. The template's name is part of it.
- **Row id of a seeded template:** `sha256("memql/campaigns/template-package\0" + accountId + "\0" + package + "\0" + path)[:32]` in hex. This mirrors `sourceTemplateID`.
- **Copy.** Plain and short, with no emoji and no jargon. VS Code status lines are at most 6 words. Fixed sentences:
  - "A newer version from the package is waiting."
  - acts **Use it** and **Dismiss**;
  - OS export act **Export emails**;
  - VS Code command **Export to the package**.
- **Never:**
  - delete a row from a deploy;
  - publish (change status to ready) from a seed;
  - touch a template while its composition is writing (the seed waits instead: it reports "skipped: MemQL is writing it");
  - run tests on port 5432 (use `127.0.0.1:55432`).
- **DB lane:** `MEMQL_DATABASE_DSN='postgres://memql:memql_dev@127.0.0.1:55432/memql?sslmode=disable' MEMQL_REQUIRE_DB=1`, one package at a time, `-timeout 30m`.
- **UI rules:** the owner's rules apply (kit pieces only; acts in the ActionBar; no chips or labels in rows; no dividers; skeleton loading; screenshots at 1400 and 520 wide, light and dark). The Email surfaces carry `data-os-dividers="none"`.
- Every commit message ends with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## Review Focus

1. **A person's edit is never overwritten.** Covers a save, a publish, a composition, and a save that lands between the seed's read and its write. The seed's write is a revision-checked save; a conflict becomes a waiting version, never a retry that overwrites.
2. **A ready template keeps sending its current version** after a deploy that changes its file, until Use it.
3. **A seed that is half done.** A deploy that fails or stops mid-seed leaves every row it touched consistent, and re-running converges with no duplicates.
4. **Hostile package files.** Path traversal through `file:`, symlinks in the tree, huge pictures, 10,000 templates, deep JSON. All are refused by name, before any write.
5. **Export, then deploy, is a no-op.** Seeding the exact exported files changes nothing and offers no waiting version.

---

### Task 1: emaildoc reads and writes package files

**Files:**
- Create: `component/compose/emaildoc/package.go`, `package_test.go`
- Test fixtures: `component/compose/emaildoc/testdata/package/` (a tiny tree with two templates, a kit and small generated PNGs)

**Interfaces:**
- `type PackageTemplate struct { Path, Slug, Name string; Document Document; JSON []byte; Hash string }`, where `JSON` is the canonical document with inlined pictures.
- `type PackageKit struct { Kit BrandKit; JSON []byte; Hash string }`
- `type PackageProblem struct { Path, Message string }`
- `func ReadPackageEmail(tree fs.FS) (templates []PackageTemplate, kit *PackageKit, problems []PackageProblem, err error)`:
  - `tree` is rooted at `email/`.
  - `err` is reserved for an unreadable tree.
  - Invalid files become problems and are left out.
  - Templates are returned in path order.
- `type PackagePicture struct { Path string; Bytes []byte }`
- `func WritePackageTemplate(slug, name string, doc Document, picture func(src string) ([]byte, string, error)) (fileJSON []byte, pictures []PackagePicture, hash string, err error)`:
  - turns every picture into a file under `templates/<slug>/` named `<role>-<first 8 hex of sha256>.<ext>`;
  - rewrites each `src` to `file:<path>`;
  - returns the hash the seed will compute from those files.
- `func WritePackageKit(kit BrandKit) (fileJSON []byte, pictures []PackagePicture, hash string, err error)`: the same for `brand.json`, under `brand/`.

- [x] **Step 1: Write the failing tests.**
  - `TestReadPackageEmailInlinesPictures`
  - `TestReadPackageEmailRefusesTraversalAndArtifacts`: each of `file:../x.png`, `file:/abs.png`, `file:a\\b.png`, `artifact:abc` and a missing file is a problem naming the file.
  - `TestReadPackageEmailLimits`: an oversize picture, a ninth picture, a 2 MiB document, 201 templates and a bad slug.
  - `TestPackageHashCoversPictures`: changing one picture byte changes the hash.
  - `TestWriteThenReadIsStable`: write a template and a kit, read them back, and get the same documents and hashes.
- [x] **Step 2: Run and confirm they fail.** `go test ./component/compose/emaildoc/ -count=1`
- [x] **Step 3: Implement.** Read with `fs.ReadFile` only. Refuse symlinks by checking `fs.Stat` mode. Reuse `Parse`, `ParseBrandKit` and the existing picture rules.
- [x] **Step 4: Run.** `go test ./component/compose/emaildoc/ -count=1`, which must PASS.
- [x] **Step 5: Commit.** (`emaildoc: a package carries templates and a brand kit as files, with their pictures beside them`)

### Task 2: The DSL: sync records, waiting versions and the builtins

**Files:**
- Modify: `dsl/campaigns/concepts.memql` (template: `packageSource object`, `pendingVersion object`; brandKit: the same two)
- Modify: `dsl/campaigns/queries.memql` (`templateForPackage {accountId!, package!, path!}`, newest first)
- Modify: `dsl/campaigns/builtins.memql`. Declare:
  - `campaignSeedPackageEmail` (server-only: annotate as the repository marks server-only builtins);
  - `campaignUsePackageVersion`;
  - `campaignDismissPackageVersion`;
  - `campaignExportEmail`.

  Handlers come in Tasks 3 and 4. Wire them to executors that refuse with "not available yet" until then, so each task stays green.
- Regenerate: `make sdk-gen`, `component/conceptfields/concept-fields.snapshot.json`

**Interfaces (descriptions say exactly this):**
- `packageSource`: `{package, path, contentHash, syncedRevision}`, "What this template was last synced from in a package, written only by the campaigns capabilities."
- `pendingVersion`: `{name, document, contentHash, at}` for a template, or `{kit, contentHash, at}` for a kit. "A newer version from the package, waiting for a person to use or dismiss it."
- `campaignSeedPackageEmail {accountId!, package!, templates: [{path, name, document, contentHash}]!, brandKit: {kit, contentHash}}`, answers `{results: [{path, outcome: created|updated|waiting|unchanged|archived|writing|failed, message}]}`.
- `campaignUsePackageVersion {templateId, accountId, expectedRevision!}`: give either `templateId` or `accountId` (the kit). It answers `{revision}`.
- `campaignDismissPackageVersion {templateId, accountId, expectedRevision!}`, which answers the same.
- `campaignExportEmail {accountId!, package!, templateIds: []string, brandKit: bool, asZip: bool}`, answers `{files: [{path, base64}]}`, or `{zip: base64}` when `asZip` is set. The whole answer is capped at 32 MiB, with the refusal "Too much to export at once. Export templates one at a time."

- [x] **Step 1:** Write the failing tests:
  - concept field and snapshot tests;
  - the builtin declaration test, which checks that the seed builtin is not callable by a client.
- [x] **Step 2:** Implement. Run `make sdk-gen concept-snapshot-check dsl-lint` and `go test ./component/campaigns/ -run Declar -count=1`.
- [x] **Step 3:** Commit (`campaigns: templates and kits record what a package synced and what waits`).

### Task 3: campaigns seeds, uses and dismisses

**Files:**
- Create: `component/campaigns/package_seed.go`, `package_seed_test.go`, `package_seed_db_test.go`
- Modify: `component/campaigns/template.go`:
  - `changeTemplate` carries `packageSource` and `pendingVersion` forward on a person's save and on a composition's submit;
  - a person's save never clears `pendingVersion`.
- Modify: `component/campaigns/brandkit.go`, with the same carry-forward on a kit save.
- Modify: `component/campaigns/capabilities.go`, which wires the three handlers.

**Behaviour (the spec's rules):**
- **No row:** create the row as a draft with the derived id.
- **Unchanged:** the hash equals `packageSource.contentHash` or `pendingVersion.contentHash`.
- **Archived:** skip.
- **Composition writing:** skip, with the outcome "writing".
- **Untouched draft:** the row's revision equals `syncedRevision`. Update it in place with a revision-checked save. A revision conflict becomes waiting.
- **Otherwise:** set `pendingVersion`.
- **Kit:** the same rules, on the newest kit row.
- **Each result** is one line, in the outcome order above.
- **`Use`:** a revision-checked save of the waiting document and name, with the status unchanged. Set `packageSource` to the waiting hash and the new revision, and clear `pendingVersion`.
- **`Dismiss`:** set `packageSource.contentHash` to the waiting hash, keeping `syncedRevision`, and clear `pendingVersion`.

- [x] **Step 1: Write the failing tests** (DB lane where rows are involved). One test per rule:
  - `TestSeedCreatesADraft`
  - `TestSeedLeavesAnUnchangedFile`
  - `TestSeedUpdatesAnUntouchedDraft`
  - `TestSeedMakesAnEditedDraftWait`
  - `TestSeedMakesAReadyTemplateWaitAndItKeepsSending`: the htmlBody is unchanged.
  - `TestSeedSkipsArchivedAndWriting`
  - `TestSeedConflictBecomesWaiting`: a save lands between the read and the write.
  - `TestUseMakesTheWaitingVersionCurrent`
  - `TestDismissNeverOffersTheSameVersionAgain`
  - `TestAPersonsSaveCarriesTheSyncAndTheWait`
  - `TestTheKitFollowsTheSameRules`
  - `TestSeedIsIdempotent`: run it twice and get no duplicates and nothing new.
- [x] **Step 2: Run them and confirm they fail.**
- [x] **Step 3: Implement.**
- [x] **Step 4: Run** `go test -count=1 -timeout 30m ./component/campaigns/`, then the DB lane alone. Both must PASS.
- [x] **Step 5: Commit** (`campaigns: a package seeds its emails as drafts, and a newer version waits instead of overwriting`).

### Task 4: campaigns exports

**Files:**
- Create: `component/campaigns/package_export.go`, `package_export_test.go`, `package_export_db_test.go`
- Modify: `component/campaigns/capabilities.go`

**Behaviour:**
- Read the chosen templates, or all that aren't archived, as the caller with organization read permission.
- Read `artifact:` pictures as the caller, and refuse a picture the caller can't read, by name.
- Use `emaildoc.WritePackageTemplate` and `WritePackageKit`.
- A template's slug is its `packageSource.path` slug when it has one. Otherwise it comes from the name: lowercased, with non-alphanumerics turned into dashes and trimmed, unique within the package by suffix `-2`, `-3`, and so on.
- Stamp each exported row's `packageSource` with the written hash and the row's current revision, as a revision-checked write.
- Build `asZip` with `archive/zip`, with the paths under `email/`.

- [x] **Step 1: Write the failing tests:**
  - `TestExportWritesFilesAndPictures`
  - `TestExportThenSeedChangesNothing`: export, then seed the exported files as a package would, and expect "unchanged" for every file.
  - `TestExportSlugsAreStableAndUnique`
  - `TestExportRefusesAnUnreadablePicture`
  - `TestExportCapsTheAnswer`
- [x] **Step 2:** Run them and confirm they fail. Then implement and run, and they must PASS.
- [x] **Step 3: Commit** (`campaigns: the Email app exports templates and the brand kit as package files`).

### Task 5: packages analyses `email/`

**Files:**
- Modify: `component/packages/analyze.go` and its report type. Add `Email {Templates int, Kit bool, Problems []{Path, Message}}`, read through `emaildoc.ReadPackageEmail(fs.Sub(tree, "email"))`.
- Modify: the confirm text, where the report renders for the person: "Emails: N templates and a brand kit for <organization>." plus one line per skipped file.
- Tests: `analyze_test.go`.

- [x] **Step 1: Write the failing tests:**
  - `TestAnalyzeReportsEmail`;
  - `TestAnalyzeEmailProblemsAreNotFatal`;
  - `TestAnalyzeWithoutEmailIsUnchanged`.
- [x] **Step 2:** Run them and confirm they fail. Then implement and run, and they must PASS.
- [x] **Step 3: Commit** (`packages: analysis reports a package's emails and the files it will skip`).

### Task 6: packages seeds on deploy

**Files:**
- Modify: `component/packages/pipeline.go`. Add a stage `seeding_email` after `rolling` and before `publishing`, in `stageOrder`.
- Create: `component/packages/email_seed.go`, `email_seed_test.go`, `email_seed_db_test.go`

**Behaviour:**
- **Skip** when the report has no email, when the package has no `accountId` (with a note), or when every hash matches. To check hashes, read `templateForPackage` and the kit row as the actor.
- **Call** `campaignSeedPackageEmail` through `engine.Execute` under the deploy actor's auth context, as `campaigns.go` does for `emailAzureSetup`, with the package's `accountId` and name.
- **Notes:** write one note line per result, through the warnings mechanism the dslDomains write uses.
- **Failures:** a builtin failure is a note. It never fails the deploy and never rolls anything back.
- **Rollback** does not touch email rows.

- [x] **Step 1: Write the failing tests:**
  - `TestSeedStageRunsAfterTheRoll`
  - `TestSeedStageSkipsWhenNothingChanged`
  - `TestSeedStageNotesEachFile`
  - `TestSeedStageNeverFailsTheDeploy`
  - `TestSeedStageWithoutOrganizationNotes`
  - `TestAutoDeploySeedsAsThePackageOwner`
- [x] **Step 2:** Run them and confirm they fail. Then implement, and run `go test -count=1 -timeout 30m ./component/packages/` plus the DB lane alone. Both must PASS.
- [x] **Step 3: Commit** (`packages: a deploy seeds the package's emails after the roll`).

### Task 7: OS: the waiting version, and Export emails

**Files:**
- Modify the Email app:
  - `clients/os/src/apps/email/rows.ts` (`pendingVersion` and `packageSource`);
  - `templates/TemplatePage.tsx`, `templates/templateActs.ts`;
  - `settings/brand/BrandPage.tsx`;
  - `actions.ts` (`useUsePackageVersion`, `useDismissPackageVersion`, `useExportEmail`);
  - `settings/CampaignPackageConfig.tsx` or the Package panel it sits in (**Export emails**, which downloads `email.zip`).
- Tests: `test/email/templates/packageVersion.test.tsx`, `test/email/settings/exportEmail.test.tsx`, plus a harness update.
- QA: `email-template-waiting`, `email-brand-waiting`, `email-settings-package`.

**Behaviour:**
- A template or kit with `pendingVersion` shows the sentence in a quiet `Notice` above the preview, and the ActionBar adds **Use it** (primary) and **Dismiss**, within the three-act limit.
- The list row is unchanged.
- Acts run through `useWrite` with the revision.
- A refusal shows its sentence.

- [x] **Steps:** failing tests, implement, then `npx vitest run test/email && make os-typecheck`. Screenshot the three scenes at 1400 and 520, light and dark, and look at each. Commit (`os: a newer version from the package waits on the template and the brand, and Email exports its files`).

### Task 8: VS Code: Export to the package, and the waiting version

**Files:**
- Modify `editors/productivity`:
  - `emailEditor.ts`, `emailView.ts`, `emailPublish.ts` (waiting version and acts);
  - `documents.ts` (read the two fields);
  - a new `exportEmail.ts` (the command);
  - `package.json` (the command contribution);
  - `emailCopy.ts`.
- Tests: `test/export-email.test.ts`, the editor tests and the gallery scenarios.

**Behaviour:**
- **Export to the package:**
  - Find the workspace folder with `memql-package.yaml`, asking which when there are several, and refusing with a sentence when there is none.
  - Read the package `name` from it.
  - Call `campaignExportEmail` for this template, or for the kit from the Brand view if the extension has one; otherwise the template only.
  - Show the list of files it will write, and write on confirm.
  - Report "Exported to email/templates/<slug>.email.json".
  - Never commit.
- **The waiting version:** in the editor, the sentence once, with **Use it** and **Dismiss** on the bar.

- [x] **Steps:** failing tests, implement, then `npm test && npm run compile && npm run gallery && npm run gallery:shoot`. Look at the shots. Commit (`productivity: export an email to the package, and use or dismiss a newer version`).

### Task 9: Docs

**Files:**
- `docs/public/operate/packages.md`: the `email/` directory, its analysis, the `seeding_email` stage, and the rules.
- `docs/public/operate/campaign-sending.md`: "Email as code", covering export, deploy, waiting versions, Use it and Dismiss.
- The spec, with a Planning revisions section if the build deviated.

- [ ] **Steps:** write the docs, then run `go test -count=1 -run 'TestDocs|TestPluginMeansPackVocabulary|TestNoVendorDomainLiterals' .`. Commit (`docs: email as code`).

### Task 10: Verify, merge, push

- [ ] Run every gate: go all packages `-p 3 -timeout 45m` with the test DB; `make os-test os-typecheck`; productivity `npm test` and `npm run compile`; `make sdk-gen-check concept-snapshot-check dsl-lint`; dslconformance; area graph; module boundaries; and `make platform-graph`, committing any change.
- [ ] Run the acceptance (spec section 7) on the local stack, with a scratch package that is never Fylo's real files.
- [ ] Merge `origin/main` into the branch, then make a `--no-ff` merge onto `origin/main` and run `git push origin HEAD:main`, as sub-project A was merged.
