// Export to the package (email as code, docs/superpowers/specs/2026-11-05-email-as-code-design.md section 5): the email open in
// the editor written into the open package's email/ folder as the files a deploy of that package brings back. Apart from VS Code
// so each rule can be tested alone; the editor supplies the ports (emailEditor.ts).
//
// THE PACKAGE is the workspace folder whose root holds memql-package.yaml: the person chooses when there are several, and is told
// when there is none. Its name is what the export records on the template (campaignExportEmail's sync stamp) and what a deploy of
// that package finds the template by, so it is read from the manifest rather than asked.
//
// NOTHING IS WRITTEN UNSEEN AND NOTHING IS COMMITTED. The files the cluster answers are shown before any is written, and each must
// be a plain path inside the package's email/ folder: the answer is the cluster's, and a path that would leave the folder is
// refused rather than written. The person reviews and commits the files as they do the package's other changes.

import { buildCampaignExportEmail } from "@znasllc-io/memql-sdk-core/client";
import { EMAIL_COPY } from "./emailCopy.js";
import { UserInputError } from "./problems.js";

const H = EMAIL_COPY.host;

/** A workspace folder that is a package: its name, and its address as a string (so the rules here need no VS Code). */
export interface PackageFolder { name: string; uri: string }

export interface ExportPorts {
  /** The workspace folders whose root holds a memql-package.yaml, with its text. */
  packageFolders(): Promise<{ folder: PackageFolder; manifest: string }[]>;
  /** Which package, when there are several; undefined when the person backs out. */
  pick(folders: PackageFolder[]): Promise<PackageFolder | undefined>;
  /** Runs one builtin on the email's cluster. */
  execute(name: string, call: string): Promise<Record<string, unknown>[]>;
  /** Shows the files about to be written into the package; true to write them. */
  confirm(folder: PackageFolder, paths: string[]): Promise<boolean>;
  /** Writes one file at a path relative to the folder, creating the folders on its way. */
  write(folder: PackageFolder, path: string, bytes: Uint8Array): Promise<void>;
}

/** What is exported: the published template, in its organization. */
export interface ExportRequest { templateId: string; accountId: string }

/** The paths written, and the template's own file among them; undefined when the person stopped before anything was written. */
export type ExportResult = { written: string[]; templateFile?: string } | undefined;

/**
 * The package's name, from its memql-package.yaml: the top-level `name`, unquoted, without a trailing comment. A `name` inside a
 * list (a deployable's) is indented and is not the package's.
 */
export function packageName(manifest: string): string {
  for (const line of manifest.split(/\r?\n/)) {
    const match = /^name:\s*(.*)$/.exec(line);
    if (!match) continue;
    let value = match[1]!.trim();
    const quoted = /^(["'])(.*?)\1/.exec(value);
    if (quoted) return quoted[2]!.trim();
    value = value.replace(/\s+#.*$/, "").trim();
    return value;
  }
  return "";
}

/** Exports the template into the package the person has open (see the header). */
export async function exportToPackage(request: ExportRequest, ports: ExportPorts): Promise<ExportResult> {
  const found = await ports.packageFolders();
  if (found.length === 0) throw new UserInputError(H.exportNoPackage);
  let chosen = found[0]!;
  if (found.length > 1) {
    const folder = await ports.pick(found.map(entry => entry.folder));
    if (folder === undefined) return undefined;
    chosen = found.find(entry => entry.folder.uri === folder.uri) ?? chosen;
  }
  const name = packageName(chosen.manifest);
  if (name === "") throw new UserInputError(H.exportNoName);
  const rows = await ports.execute("campaignExportEmail", buildCampaignExportEmail({
    accountId: request.accountId, package: name, templateIds: [request.templateId], brandKit: false, asZip: false,
  }));
  const files = filesOf(rows[0]);
  if (files.length === 0) throw new Error("The cluster did not return the email’s files.");
  if (!await ports.confirm(chosen.folder, files.map(file => file.path))) return undefined;
  for (const file of files) await ports.write(chosen.folder, file.path, file.bytes);
  const paths = files.map(file => file.path);
  const templateFile = paths.find(path => path.endsWith(".email.json"));
  return { written: paths, ...(templateFile ? { templateFile } : {}) };
}

/** A plain path inside the package's email/ folder: no "..", no "." step, no leading slash, no backslash. */
function insideEmailFolder(path: string): boolean {
  if (!path.startsWith("email/") || path.includes("\\")) return false;
  return path.split("/").every(part => part !== "" && part !== "." && part !== "..");
}

/** The answer's files, every one checked before any is written. */
function filesOf(row: Record<string, unknown> | undefined): { path: string; bytes: Uint8Array }[] {
  const list = Array.isArray(row?.files) ? row.files : [];
  return list.map(item => {
    const entry = typeof item === "object" && item !== null ? item as Record<string, unknown> : {};
    const path = typeof entry.path === "string" ? entry.path : "";
    const base64 = typeof entry.base64 === "string" ? entry.base64 : "";
    if (!insideEmailFolder(path)) throw new Error(`The cluster answered a file outside the email folder: ${path}`);
    return { path, bytes: Uint8Array.from(atob(base64), char => char.charCodeAt(0)) };
  });
}
