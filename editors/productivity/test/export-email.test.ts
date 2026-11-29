import { test } from "node:test";
import assert from "node:assert/strict";
import { EMAIL_COPY, fill } from "../src/emailCopy.js";
import { exportToPackage, packageName, type ExportPorts, type PackageFolder } from "../src/exportEmail.js";
import { UserInputError } from "../src/problems.js";

// EXPORT TO THE PACKAGE (email as code): the email open in the editor, written into the open package's email/ folder as the
// files a deploy of that package brings back. The package is the workspace folder whose root holds memql-package.yaml (the
// person chooses when there are several, and is told when there is none); its name is what the export records; the files are
// shown before anything is written; nothing is committed.

const H = EMAIL_COPY.host;
const b64 = (text: string) => btoa(text);
const SITE: PackageFolder = { name: "acme-site", uri: "file:///work/acme-site" };
const SHOP: PackageFolder = { name: "acme-shop", uri: "file:///work/acme-shop" };

function fakePorts(over: Partial<ExportPorts> & { folders?: { folder: PackageFolder; manifest: string }[] } = {}) {
  const calls: { name: string; call: string }[] = [];
  const written: { folder: string; path: string; text: string }[] = [];
  const confirmed: string[][] = [];
  const ports: ExportPorts = {
    packageFolders: async () => over.folders ?? [{ folder: SITE, manifest: "formatVersion: 1\nname: acme-site\ndeployables: []\n" }],
    pick: over.pick ?? (async folders => folders[0]),
    execute: over.execute ?? (async (name, call) => {
      calls.push({ name, call });
      return [{ files: [
        { path: "email/templates/welcome.email.json", base64: b64("{\n  \"name\": \"Welcome\"\n}\n") },
        { path: "email/templates/welcome/hero-adbf6a62.png", base64: b64("PNG") },
      ] }];
    }),
    confirm: over.confirm ?? (async (_folder, paths) => { confirmed.push(paths); return true; }),
    write: async (folder, path, bytes) => { written.push({ folder: folder.name, path, text: new TextDecoder().decode(bytes) }); },
  };
  return { ports, calls, written, confirmed };
}

test("the package's name is its manifest's top-level name, unquoted", () => {
  assert.equal(packageName("formatVersion: 1\nname: acme-site\n"), "acme-site");
  assert.equal(packageName("name: \"Acme Site\"  \nother: 1\n"), "Acme Site");
  assert.equal(packageName("name: 'fylo' # the shop\n"), "fylo");
  assert.equal(packageName("deployables:\n  - name: storefront\n"), "", "a deployable's name is not the package's");
  assert.equal(packageName(""), "");
});

test("writes the template's files into the package after showing them, and says where the email went", async () => {
  const f = fakePorts();
  const result = await exportToPackage({ templateId: "t1", accountId: "acme-org" }, f.ports);
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0]!.name, "campaignExportEmail");
  for (const part of ['accountId: "acme-org"', 'package: "acme-site"', 'templateIds: ["t1"]', "brandKit: false", "asZip: false"]) {
    assert.ok(f.calls[0]!.call.includes(part), `the call carries ${part}: ${f.calls[0]!.call}`);
  }
  assert.deepEqual(f.confirmed, [["email/templates/welcome.email.json", "email/templates/welcome/hero-adbf6a62.png"]]);
  assert.deepEqual(f.written.map(w => `${w.folder}:${w.path}`), ["acme-site:email/templates/welcome.email.json", "acme-site:email/templates/welcome/hero-adbf6a62.png"]);
  assert.equal(f.written[1]!.text, "PNG");
  assert.deepEqual(result, { written: ["email/templates/welcome.email.json", "email/templates/welcome/hero-adbf6a62.png"], templateFile: "email/templates/welcome.email.json" });
  assert.equal(fill(H.exported, { path: result!.templateFile! }), "Exported to email/templates/welcome.email.json");
});

test("asks which package when the workspace holds several, and stops when the person backs out", async () => {
  const folders = [
    { folder: SITE, manifest: "name: acme-site\n" },
    { folder: SHOP, manifest: "name: acme-shop\n" },
  ];
  const chose = fakePorts({ folders, pick: async list => list.find(f => f.name === "acme-shop") });
  await exportToPackage({ templateId: "t1", accountId: "acme-org" }, chose.ports);
  assert.ok(chose.calls[0]!.call.includes('package: "acme-shop"'));
  assert.ok(chose.written.every(w => w.folder === "acme-shop"));

  const backed = fakePorts({ folders, pick: async () => undefined });
  assert.equal(await exportToPackage({ templateId: "t1", accountId: "acme-org" }, backed.ports), undefined);
  assert.equal(backed.calls.length, 0, "nothing is asked of the cluster");
});

test("refuses with a sentence when no folder is a package, or the package has no name", async () => {
  await assert.rejects(exportToPackage({ templateId: "t1", accountId: "acme-org" }, fakePorts({ folders: [] }).ports),
    (error: unknown) => error instanceof UserInputError && error.message === H.exportNoPackage);
  await assert.rejects(exportToPackage({ templateId: "t1", accountId: "acme-org" }, fakePorts({ folders: [{ folder: SITE, manifest: "formatVersion: 1\n" }] }).ports),
    (error: unknown) => error instanceof UserInputError && error.message === H.exportNoName);
});

test("writes nothing the person did not confirm, and nothing outside the package's email folder", async () => {
  const declined = fakePorts({ confirm: async () => false });
  assert.equal(await exportToPackage({ templateId: "t1", accountId: "acme-org" }, declined.ports), undefined);
  assert.deepEqual(declined.written, []);

  for (const path of ["../outside.txt", "email/../outside.txt", "/etc/passwd", "email\\templates\\x.email.json", "src/main.ts"]) {
    const hostile = fakePorts({ execute: async () => [{ files: [{ path, base64: b64("x") }] }] });
    await assert.rejects(exportToPackage({ templateId: "t1", accountId: "acme-org" }, hostile.ports), `refuses ${path}`);
    assert.deepEqual(hostile.written, [], `writes nothing for ${path}`);
  }
});
