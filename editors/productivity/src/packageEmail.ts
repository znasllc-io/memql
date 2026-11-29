// A package's template file (email as code, docs/superpowers/specs/2026-11-05-email-as-code-design.md): an email in the
// email/ folder of a package checkout, with its template's "name" and optional "purpose" first and its pictures as file:
// paths inside that folder. A deploy of the package reads it (component/compose/emaildoc/package.go) and the editor opens
// it the same way, so every rule here is the engine's, kept beside its reason. Pure: the host (emailEditor.ts) supplies
// the file reads.
//
// WHICH FILE. email/templates/<slug>.email.json, directly in templates/ (a deploy reads no other), the slug lowercase
// letters and digits in hyphen-joined runs of at most 80 characters. The host also requires memql-package.yaml beside
// email/: the folder Export to the package writes into (exportEmail.ts).
//
// THE PREVIEW is the cluster's emailRender, which knows neither the two keys nor the package's folder: the email is sent
// without them and with each file: picture as the picture itself, under the limits a deploy applies. A picture a deploy
// would refuse is refused before the preview, in the deploy's words, so the person meets it in the editor, not at deploy.
//
// PICTURES ARE THE PACKAGE'S. A Library picture (artifact:) means nothing on another cluster, so a package's email never
// takes one (emailDocument.ts refuses it on an edit); an uploaded picture is written beside the file, in templates/<slug>/.

import type { EmailDocument } from "./emailDocument.js";
import { UserInputError } from "./problems.js";

/** The deploy's slug rule (slugPattern and maxSlugLength in package.go). */
const SLUG = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const MAX_SLUG = 80;
const TEMPLATE_FILE = /(?:^|\/)email\/templates\/([^/]+)\.email\.json$/;

/** The limits of a template's pictures (MaxPackageImages and maxPictureRefs in package.go, MaxImageBytes and MaxBytes in doc.go). */
const MAX_PICTURES = 8;
const MAX_REFERENCES = 64;
const MAX_PICTURE_BYTES = 1 << 20;
const MAX_EMAIL_BYTES = 2 << 20;
/** The members that hold a picture, at any depth (pictureKeys in package.go). */
const PICTURE_KEYS: ReadonlySet<string> = new Set(["src", "icon", "onColour", "wide", "photo", "picture"]);
/** ErrFileTooLarge in doc.go. */
const TOO_LARGE = "This email file is larger than 2 MiB. Use fewer or smaller pictures.";

/** The template's slug when `path` is a package's template file, else undefined. */
export function packageTemplateSlug(path: string): string | undefined {
  const slug = TEMPLATE_FILE.exec(path)?.[1];
  return slug !== undefined && slug.length <= MAX_SLUG && SLUG.test(slug) ? slug : undefined;
}

/** The email a package's template file holds, as the cluster is sent it: without the file's "name" and "purpose". */
export function renderDocument(doc: EmailDocument): EmailDocument {
  const sent: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(doc)) if (key !== "name" && key !== "purpose") sent[key] = value;
  return sent as unknown as EmailDocument;
}

/** The purpose a package's template file names, to judge its preview by; none when it names none. */
export function filePurpose(doc: EmailDocument): "marketing" | "transactional" | undefined {
  const purpose = (doc as unknown as Record<string, unknown>).purpose;
  return purpose === "marketing" || purpose === "transactional" ? purpose : undefined;
}

/**
 * A copy of `doc` with each file: picture replaced by the picture itself, read through `read` (a path relative to the
 * package's email folder; undefined when there is no such file), as a deploy inlines them (inlinePictures in package.go):
 * members in key order, each file read once, the same limits and the same refusals. Anything else is left as it is.
 */
export async function inlinePackagePictures(doc: EmailDocument, read: (path: string) => Promise<Uint8Array | undefined>): Promise<EmailDocument> {
  const copy = JSON.parse(JSON.stringify(doc)) as unknown;
  const cache = new Map<string, string>();
  let references = 0, bytes = 0;

  const load = async (ref: string, path: string): Promise<string> => {
    const shown = clip(ref, 80);
    if (!insideEmailFolder(path)) throw new UserInputError(`The picture ${shown} must be a path inside the email folder, without .. or a leading slash.`);
    const data = await read(path);
    if (data === undefined) throw new UserInputError(`The picture ${shown} isn’t in the package’s email folder.`);
    if (data.length > MAX_PICTURE_BYTES) throw new UserInputError(`The picture ${shown} is larger than 1 MiB.`);
    const mime = pictureType(data);
    if (mime === undefined) throw new UserInputError(`The picture ${shown} is not a PNG, JPEG or GIF.`);
    return `data:${mime};base64,${base64(data)}`;
  };
  const resolve = async (ref: string): Promise<string> => {
    if (ref.startsWith("artifact:")) throw new UserInputError(`The picture ${clip(ref, 60)} is a Library reference, which means nothing on another cluster. Use a file: picture.`);
    if (!ref.startsWith("file:")) return ref;
    if (++references > MAX_REFERENCES) throw new UserInputError(`The file names more than ${MAX_REFERENCES} pictures.`);
    const path = ref.slice("file:".length);
    let uri = cache.get(path);
    if (uri === undefined) {
      uri = await load(ref, path);
      cache.set(path, uri);
      if (cache.size > MAX_PICTURES) throw new UserInputError(`A template may use at most ${MAX_PICTURES} pictures.`);
    }
    // Every reference counts, as the deploy counts them: the picture is in the email once for each place it is used.
    bytes += uri.length;
    if (bytes > MAX_EMAIL_BYTES) throw new UserInputError(TOO_LARGE);
    return uri;
  };
  const walk = async (node: unknown): Promise<void> => {
    if (Array.isArray(node)) { for (const item of node) await walk(item); return; }
    if (typeof node !== "object" || node === null) return;
    const object = node as Record<string, unknown>;
    for (const key of Object.keys(object).sort()) {
      const value = object[key];
      if (typeof value === "string" && PICTURE_KEYS.has(key)) object[key] = await resolve(value);
      else await walk(value);
    }
  };
  await walk(copy);
  return copy as EmailDocument;
}

/**
 * Where an uploaded picture goes: beside the template's file, in templates/<slug>/, under the picture's own name, or
 * "<name>-2", "<name>-3" and so on when `taken` (paths relative to the email folder) already holds it. A character a
 * deploy refuses in a path becomes a hyphen.
 */
export function packagePicturePath(slug: string, fileName: string, taken: ReadonlySet<string>): string {
  let name = fileName.replace(/[\\/\u0000-\u001f\u007f]/g, "-");
  if (name === "" || name === "." || name === "..") name = "picture";
  const dot = name.lastIndexOf(".");
  const stem = dot > 0 ? name.slice(0, dot) : name, extension = dot > 0 ? name.slice(dot) : "";
  for (let n = 1; ; n++) {
    const candidate = `templates/${slug}/${n === 1 ? name : `${stem}-${n}${extension}`}`;
    if (!taken.has(candidate)) return candidate;
  }
}

/** A path a deploy reads a picture from (inliner.load in package.go): inside the email folder, every step a name. */
function insideEmailFolder(path: string): boolean {
  if (path === "" || path.includes("\\") || path.startsWith("/") || /[\u0000-\u001f\u007f]/.test(path)) return false;
  return path.split("/").every(part => part !== "" && part !== "." && part !== "..");
}

/** The picture's type from its first bytes, as the engine sniffs it: PNG, JPEG or GIF, else undefined. */
function pictureType(data: Uint8Array): string | undefined {
  const starts = (...signature: number[]) => signature.every((byte, i) => data[i] === byte);
  if (starts(0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a)) return "image/png";
  if (starts(0xff, 0xd8, 0xff)) return "image/jpeg";
  if (starts(0x47, 0x49, 0x46, 0x38, 0x37, 0x61) || starts(0x47, 0x49, 0x46, 0x38, 0x39, 0x61)) return "image/gif";
  return undefined;
}

/** Base64 without Node's Buffer: the extension also runs in VS Code for the Web. */
function base64(data: Uint8Array): string {
  let binary = "";
  for (let i = 0; i < data.length; i += 0x8000) binary += String.fromCharCode(...data.subarray(i, i + 0x8000));
  return btoa(binary);
}

/** At most `limit` characters of a reference, for a sentence that quotes it. */
function clip(text: string, limit: number): string {
  const characters = [...text];
  return characters.length <= limit ? text : characters.slice(0, limit).join("") + "…";
}
