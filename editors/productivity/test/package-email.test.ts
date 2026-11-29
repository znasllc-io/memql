// A package's template file (email as code, docs/superpowers/specs/2026-11-05-email-as-code-design.md): the editor opens
// one, keeps its "name" and "purpose", previews it as a deploy would read it and offers no publish act
// (src/packageEmail.ts). The rules mirror the engine's reader, component/compose/emaildoc/package.go.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { EMAIL_COPY } from "../src/emailCopy.js";
import { editEmail, emailSchema, packageEmailSchema, readEmail, writeEmail, type EmailDocument } from "../src/emailDocument.js";
import { editorBar, type BarInput } from "../src/emailPublish.js";
import { inlinePackagePictures, packagePicturePath, packageTemplateSlug, renderDocument } from "../src/packageEmail.js";
import { UserInputError } from "../src/problems.js";

const theme = { page: "#eef0f3", canvas: "#ffffff", primary: "#1f5f8b", secondary: "#5b8fb9", accent: "#d9534f", tint: "#f6f4ef", text: "#2b2b2b", muted: "#8a8f98", headingFont: "Georgia", bodyFont: "Arial" };
const hero = { id: "hero", type: "image", src: "file:templates/welcome/hero.png", alt: "Hero" };
/** A template file as Email's export writes one (WritePackageTemplate): "name" first, "purpose" after it, then the email. */
const packageFile = (extra: Record<string, unknown> = {}, blocks: unknown[] = [hero]) =>
  JSON.stringify({ name: "Welcome", purpose: "transactional", ...extra, subject: "Hello", theme, blocks }, null, 2) + "\n";
const asPackage = { packageTemplate: true } as const;
const refuses = (run: () => unknown, message: RegExp) => assert.throws(run, (error: unknown) => {
  assert.ok(error instanceof UserInputError, `expected a UserInputError, got ${String(error)}`);
  assert.match(error.message, message);
  return true;
});
const rejects = (running: Promise<unknown>, message: RegExp) => assert.rejects(running, (error: unknown) => {
  assert.ok(error instanceof UserInputError, `expected a UserInputError, got ${String(error)}`);
  assert.match(error.message, message);
  return true;
});

const PNG = Uint8Array.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 0x49, 0x48, 0x44, 0x52]);
const JPEG = Uint8Array.from([0xff, 0xd8, 0xff, 0xe0, 0, 16, 0x4a, 0x46, 0x49, 0x46, 0]);
const GIF = Uint8Array.from([0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 1, 0, 1, 0]);
const base64 = (bytes: Uint8Array) => Buffer.from(bytes).toString("base64");
const files = (entries: Record<string, Uint8Array>) => async (path: string) => entries[path];
const blocksOf = (doc: EmailDocument) => (doc as unknown as { blocks: Record<string, unknown>[] }).blocks;

test("a package's template file is email/templates/<slug>.email.json, by the deploy's slug rule", () => {
  assert.equal(packageTemplateSlug("/work/acme/email/templates/welcome.email.json"), "welcome");
  assert.equal(packageTemplateSlug("email/templates/order-shipped.email.json"), "order-shipped");
  assert.equal(packageTemplateSlug(`/work/acme/email/templates/${"a".repeat(80)}.email.json`), "a".repeat(80));
  for (const path of [
    "/work/acme/email/templates/nested/welcome.email.json", "/work/acme/email/welcome.email.json", "/work/acme/templates/welcome.email.json",
    "/work/acme/email/templates/Welcome.email.json", "/work/acme/email/templates/two--dashes.email.json", "/work/acme/email/templates/-welcome.email.json",
    `/work/acme/email/templates/${"a".repeat(81)}.email.json`, "/work/acme/email/templates/welcome.json", "/work/acme/email/templates/.email.json",
  ]) assert.equal(packageTemplateSlug(path), undefined, path);
});

test("a package's template file reads with its name and purpose, checked as a deploy checks them", () => {
  const doc = readEmail(packageFile(), asPackage) as unknown as Record<string, unknown>;
  assert.equal(doc.name, "Welcome");
  assert.equal(doc.purpose, "transactional");
  assert.equal((readEmail(packageFile({ purpose: undefined }), asPackage) as unknown as Record<string, unknown>).purpose, undefined, "the purpose is optional");
  assert.ok(readEmail(JSON.stringify({ name: "Plain note", subject: "Hi", textBody: "Hello", htmlBody: "" }), asPackage), "an HTML email too");
  assert.ok(readEmail(packageFile({ name: "é".repeat(200) }), asPackage), "200 characters, not 200 bytes");

  refuses(() => readEmail(JSON.stringify({ subject: "Hi", textBody: "Hello", htmlBody: "" }), asPackage), /needs a top-level "name"/);
  for (const name of ["", "   ", 7, null, "x".repeat(201)]) refuses(() => readEmail(packageFile({ name }), asPackage), /"name" must be text of 1 to 200 characters/);
  for (const purpose of ["", "Marketing", "billing", null, 1]) refuses(() => readEmail(packageFile({ purpose }), asPackage), /"purpose" must be "marketing" or "transactional"/);
  // The rest of the file is an email, read as any email is.
  refuses(() => readEmail(packageFile({ accountId: "acme" }), asPackage), /Remove "accountId" in Source/);
  // Anywhere else the two keys are what they always were: not an email's.
  refuses(() => readEmail(packageFile()), /Remove "name" in Source/);
});

test("an edit keeps the name and the purpose first, where the export writes them", () => {
  const before = packageFile();
  assert.equal(writeEmail(readEmail(before, asPackage)), before, "an unchanged file writes back byte for byte");
  const after = writeEmail(editEmail(readEmail(before, asPackage), { kind: "preheader", value: "Soon" }));
  assert.deepEqual(Object.keys(JSON.parse(after)), ["name", "purpose", "subject", "preheader", "theme", "blocks"]);
  const renamed = writeEmail(editEmail(readEmail(before, asPackage), { kind: "field", block: "hero", field: "alt", value: "Our hero" }));
  assert.deepEqual(Object.keys(JSON.parse(renamed)), ["name", "purpose", "subject", "theme", "blocks"]);
});

test("the email sent for a preview leaves out the name and the purpose, and the file keeps them", () => {
  const doc = readEmail(packageFile(), asPackage);
  const sent = renderDocument(doc) as unknown as Record<string, unknown>;
  assert.equal("name" in sent, false);
  assert.equal("purpose" in sent, false);
  assert.deepEqual(Object.keys(sent), ["subject", "theme", "blocks"]);
  assert.equal((doc as unknown as Record<string, unknown>).name, "Welcome");
});

test("a file: picture is sent as the picture itself, as a deploy reads it", async () => {
  const doc = renderDocument(readEmail(packageFile({}, [
    hero,
    { id: "again", type: "image", src: "file:templates/welcome/hero.png", alt: "Again" },
    { id: "team", type: "image", src: "file:templates/welcome/team.jpg", alt: "Team" },
    { id: "wave", type: "image", src: "data:image/gif;base64,R0lGODlh", alt: "Kept" },
    { id: "empty", type: "image", src: "", alt: "" },
  ]), asPackage));
  const read: string[] = [];
  const sent = await inlinePackagePictures(doc, async path => { read.push(path); return ({ "templates/welcome/hero.png": PNG, "templates/welcome/team.jpg": JPEG } as Record<string, Uint8Array>)[path]; });
  const [first, again, team, wave, empty] = blocksOf(sent);
  assert.equal(first!.src, `data:image/png;base64,${base64(PNG)}`);
  assert.equal(again!.src, first!.src);
  assert.equal(team!.src, `data:image/jpeg;base64,${base64(JPEG)}`);
  assert.equal(wave!.src, "data:image/gif;base64,R0lGODlh", "an embedded picture is left as it is");
  assert.equal(empty!.src, "");
  assert.deepEqual(read, ["templates/welcome/hero.png", "templates/welcome/team.jpg"], "each picture is read once");
  assert.equal(blocksOf(doc)[0]!.src, "file:templates/welcome/hero.png", "the document given is not changed");

  // Every member that holds a picture, at any depth: a footer link's icon too.
  const nested = await inlinePackagePictures({ subject: "x", links: [{ icon: "file:templates/welcome/wave.gif" }] } as unknown as EmailDocument, files({ "templates/welcome/wave.gif": GIF }));
  assert.equal((nested as unknown as { links: { icon: string }[] }).links[0]!.icon, `data:image/gif;base64,${base64(GIF)}`);
});

test("a picture a deploy would refuse is refused before the preview, in the deploy's words", async () => {
  const one = (src: string) => renderDocument(readEmail(packageFile({}, [{ ...hero, src }]), asPackage));
  const read = files({ "templates/welcome/hero.png": PNG, "templates/welcome/big.png": new Uint8Array(1024 * 1024 + 1).fill(0x89), "templates/welcome/notes.txt": new TextEncoder().encode("hello") });
  await rejects(inlinePackagePictures(one("artifact:0123abc"), read), /The picture artifact:0123abc is a Library reference, which means nothing on another cluster\. Use a file: picture\./);
  for (const src of ["file:../hero.png", "file:/templates/welcome/hero.png", "file:templates\\welcome\\hero.png", "file:templates/./welcome/hero.png", "file:templates//welcome/hero.png", "file:"]) {
    await rejects(inlinePackagePictures(one(src), read), /must be a path inside the email folder, without \.\. or a leading slash/);
  }
  await rejects(inlinePackagePictures(one("file:templates/welcome/missing.png"), read), /The picture file:templates\/welcome\/missing\.png isn’t in the package’s email folder\./);
  await rejects(inlinePackagePictures(one("file:templates/welcome/big.png"), read), /is larger than 1 MiB/);
  await rejects(inlinePackagePictures(one("file:templates/welcome/notes.txt"), read), /is not a PNG, JPEG or GIF/);
});

test("a template uses at most 8 pictures and names at most 64, as a deploy allows", async () => {
  const many = (count: number, distinct: boolean) => renderDocument(readEmail(packageFile({}, Array.from({ length: count }, (_, i) =>
    ({ id: `p${i}`, type: "image", src: `file:templates/welcome/${distinct ? i : 0}.png`, alt: "" }))), asPackage));
  const any = async () => PNG;
  await inlinePackagePictures(many(8, true), any);
  await rejects(inlinePackagePictures(many(9, true), any), /A template may use at most 8 pictures\./);
  await inlinePackagePictures(many(64, false), any);
  await rejects(inlinePackagePictures(many(65, false), any), /The file names more than 64 pictures\./);
  // And the email with its pictures stays inside the 2 MiB an email file may be.
  const large = new Uint8Array(700 * 1024); large.set(PNG);
  await rejects(inlinePackagePictures(many(3, true), async () => large), /larger than 2 MiB/);
});

test("an uploaded picture goes beside the file, under a name no other picture has", () => {
  assert.equal(packagePicturePath("welcome", "hero.png", new Set()), "templates/welcome/hero.png");
  assert.equal(packagePicturePath("welcome", "hero.png", new Set(["templates/welcome/hero.png"])), "templates/welcome/hero-2.png");
  assert.equal(packagePicturePath("welcome", "hero.png", new Set(["templates/welcome/hero.png", "templates/welcome/hero-2.png"])), "templates/welcome/hero-3.png");
  assert.equal(packagePicturePath("welcome", "Spring banner.PNG", new Set()), "templates/welcome/Spring banner.PNG");
});

test("a package's template file is published by deploying its package: the bar offers no act", () => {
  const base: BarInput = { connected: true, invalid: false, local: true, organization: { id: "acme", name: "Acme" }, dirty: false, issues: 0, unchanged: false, packageFile: true };
  assert.deepEqual(editorBar(base), { state: EMAIL_COPY.editor.packageFile, acts: [] });
  assert.deepEqual(editorBar({ ...base, dirty: true }), { state: EMAIL_COPY.editor.packageFile, acts: [] }, "VS Code's Save saves it");
  assert.deepEqual(editorBar({ ...base, connected: false }).acts, ["connect"], "the preview is the cluster's");
  assert.deepEqual(editorBar({ ...base, invalid: true }).acts, ["openSource"]);
  assert.equal(editorBar({ ...base, organization: undefined }).state, EMAIL_COPY.editor.chooseOrganization);
  assert.deepEqual(editorBar({ ...base, packageFile: false }).acts, ["saveToMemQL"], "any other email on this computer is saved to MemQL");
});

test("a package's template file has a schema of its own: the email's, with the name and the purpose", () => {
  const generated = JSON.stringify(packageEmailSchema(), null, 2) + "\n";
  if (process.env.MEMQL_UPDATE_SCHEMA === "1") writeFileSync("media/package-email.schema.json", generated);
  assert.equal(readFileSync("media/package-email.schema.json", "utf8"), generated, "run MEMQL_UPDATE_SCHEMA=1 npm test and review the diff");
  type Kind = { required: string[]; properties: Record<string, { enum?: string[]; maxLength?: number }> };
  const kinds = (schema: Record<string, unknown>) => (schema as { definitions: Record<string, Kind> }).definitions;
  for (const kind of ["layoutEmail", "customEmail"]) {
    const own = kinds(packageEmailSchema())[kind]!;
    assert.deepEqual(own.required.slice(0, 1), ["name"], kind);
    assert.equal(own.properties.name!.maxLength, 200);
    assert.deepEqual(own.properties.purpose!.enum, ["marketing", "transactional"]);
    assert.deepEqual(Object.keys(own.properties).slice(0, 2), ["name", "purpose"]);
    assert.equal("name" in kinds(emailSchema())[kind]!.properties, false, "an email's own schema is unchanged");
  }
  assert.deepEqual({ ...kinds(packageEmailSchema()).theme }, { ...kinds(emailSchema()).theme }, "everything else is the email's");
});

test("VS Code checks a package's template file against its own schema, and every other email against the email's", () => {
  const manifest = JSON.parse(readFileSync("package.json", "utf8")) as { contributes: { jsonValidation: { fileMatch: string[]; url: string }[] } };
  const entry = (url: string) => manifest.contributes.jsonValidation.find(candidate => candidate.url === url);
  assert.deepEqual(entry("./media/email.schema.json")?.fileMatch, ["*.email.json", "!**/email/templates/*.email.json"]);
  assert.deepEqual(entry("./media/package-email.schema.json")?.fileMatch, ["**/email/templates/*.email.json"]);
});
