import { editorArtifactURL, editorTemplateURL } from "../../../items/editorPreference";
import type { ActSpec } from "../acts";
import { compositionFailed, isPublished, isWriting, mayRetry, templateIsArchived, templateName, type TemplateRecord, type TemplateRow } from "../rows";

// WHAT A TEMPLATE'S PAGE OFFERS (DESIGN.md rule 12), as a pure table.
//
// A template is WRITTEN IN THE EDITOR (spec 1.6, Ruling 9): its page opens the
// editor, and puts the template away or brings it back. Nothing here edits it.
//
//   draft       Archive                  Open in editor
//   published   Archive (asks)           Open in editor
//   asking      Keep                     Archive (does it)
//   archived                             Restore
//   writing     Cancel                   (MemQL is writing the email)
//   waiting     Open in editor, Dismiss  Use it (a newer version from the package)
//   failed      the usual acts, then Retry (primary, last): at most three
//
// A NEWER VERSION FROM THE PACKAGE (email as code) is the decision the page's
// notice asks for, so while one waits the bar is that decision: Use it
// (primary, last) and Dismiss, with the editor beside them, within the three.
// Archive comes back once it is decided. It never comes before Restore or
// Cancel: an archived template is put away first, and a template MemQL is
// writing is MemQL's until it stops. Use it ends a failed composition as a
// person's save does, so it stands in for Retry as well.
//
// Retry is the person's who asked MemQL to write the email, and nobody else's:
// a retry reads the files the request names as whoever runs it, and the engine
// refuses anyone else's. Anyone else sees the usual acts. Cancel is open to
// every writer.
//
// A published template is asked about before it is archived, because
// campaigns and automations that use it stop being able to send it; a draft
// sends nothing, so its Archive does it. The Archive that asks and the Archive
// that does are two acts with two ids, so the page can tell them apart. An
// archived template comes back first and is opened after.

const ARCHIVE_NOW: ActSpec = { id: "archive-now", label: "Archive", text: true };
const ARCHIVE_ASKS: ActSpec = { id: "archive", label: "Archive", text: true };
const KEEP: ActSpec = { id: "keep", label: "Keep", text: true };
const ARCHIVE_CONFIRMED: ActSpec = { id: "archive-confirmed", label: "Archive", tone: "danger" };
const OPEN_IN_EDITOR: ActSpec = { id: "open-editor", label: "Open in editor", tone: "primary" };
const OPEN_QUIETLY: ActSpec = { id: "open-editor", label: "Open in editor" };
const CANCEL: ActSpec = { id: "cancel-composition", label: "Cancel" };
const RETRY: ActSpec = { id: "retry-composition", label: "Retry", tone: "primary" };
const RESTORE: ActSpec = { id: "restore", label: "Restore", tone: "primary" };
const DISMISS_VERSION: ActSpec = { id: "dismiss-version", label: "Dismiss", text: true };
const USE_VERSION: ActSpec = { id: "use-version", label: "Use it", tone: "primary" };

/**
 * What a template's page offers `viewer` (the signed-in user's id), given what
 * is being asked of it and whether a newer version from the package waits.
 */
export function templateActs(t: TemplateRow, asking: "" | "archive", viewer: string, waiting = false): ActSpec[] {
  if (templateIsArchived(t)) return [RESTORE];
  // While MemQL writes the email, the only thing to do is stop it: the editor
  // and Archive would be racing the writer.
  if (isWriting(t)) return [CANCEL];
  if (asking === "archive" && isPublished(t)) return [KEEP, ARCHIVE_CONFIRMED];
  if (waiting) return [OPEN_QUIETLY, DISMISS_VERSION, USE_VERSION];
  // After a failure Retry is what the state is for, so it is last; the usual
  // acts keep their order before it, and all three fit.
  if (mayRetry(t, viewer)) return [isPublished(t) ? ARCHIVE_ASKS : ARCHIVE_NOW, OPEN_QUIETLY, RETRY];
  if (compositionFailed(t)) return [isPublished(t) ? ARCHIVE_ASKS : ARCHIVE_NOW, OPEN_IN_EDITOR];
  if (!isPublished(t)) return [ARCHIVE_NOW, OPEN_IN_EDITOR];
  return [ARCHIVE_ASKS, OPEN_IN_EDITOR];
}

/** A file name long enough to say the template and short enough to keep its extension. */
const NAME_CHARS = 160;

/**
 * Where "Open in editor" goes: the Library file the template was published
 * from, when it has one -- that is the email as it is written -- and otherwise
 * the template itself, as a file. Either way the extension picks the email
 * editor.
 */
export function templateEditorURL(domain: string, t: TemplateRow): string {
  const name = templateName(t).slice(0, NAME_CHARS);
  return t.sourceArtifactId !== "" ? editorArtifactURL(domain, t.sourceArtifactId, `${name}.email.json`) : editorTemplateURL(domain, t.id, name);
}

/**
 * The email a template holds, as the document it was saved from: the stored
 * document, or -- for a template saved before documents existed -- the custom
 * email its bodies make. What the template's page hands the renderer. From the
 * template read whole, by id: a list row holds none of it. (Archive and Restore
 * send none: the engine reads no content for either.)
 */
export function lifecycleContent(t: TemplateRecord): Record<string, unknown> {
  return t.document ?? { subject: t.subject, textBody: t.textBody, htmlBody: t.htmlBody };
}
