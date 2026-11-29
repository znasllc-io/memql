# MemQL Productivity Tools

Documents, email templates, and PDFs in Visual Studio Code and Cursor, using
the same MemQL icon and the connection provided by the **MemQL** extension.
Supported hosts are desktop and VS Code for the Web on macOS and Linux.
Windows is not supported.

Install **MemQL** and **MemQL Productivity Tools** together. The MemQL extension
owns cluster selection, sign-in, credentials, language tools, and native cluster
installation. Productivity Tools adds file work; it does not install clusters
or keep another set of credentials.

- Offline: read Markdown, edit its source, or split source and rendered content; compose and preview `*.email.json` templates,
  view PDFs, rotate pages, and add text. PDF editing supports undo, redo, Save,
  Save As, and recovery backups. It does not replace arbitrary existing PDF text.
- Connected: open individual `memql-file:` resources from MemQL Files and save
  new revisions, and add comments to selected Markdown passages. Feedback is stored
  against the saved revision; older anchors stay marked as earlier revisions. Concurrent changes are refused instead of overwritten. A
  change of cluster or connection invalidates the previous document's save.
- Opening ZIP archives downloads them intact. They cannot be edited or opened
  as workspaces. Explicitly selecting one as a Materializer reference lets the
  backend inspect supported resource members in memory.

Files larger than 32 MiB should be downloaded through MemQL Files. Browser
file access follows VS Code's file-picker permissions. PDF content is rendered
from supplied bytes with local fonts and workers; the viewer has no remote
document loading or script execution from the PDF.

Discussion replies and threaded resolution are not available yet. Comments
and explicitly approved Markdown revision jobs are supported.

For a checkout, build the SDK first, then `npm ci` and `npm run compile` in
this directory. `npm test` exercises pure logic. The host suite uses
`node test/runner.cjs` for web or `node test/runner.cjs --desktop` for desktop,
after both extensions have been compiled. `npm run package` creates a VSIX
with both entry points; it does not publish it.

Markdown has **Source**, **Read**, and **Review** modes. Read is a clean reading
surface with **Copy** and **Add note** for selected text. Review adds **Feedback** to that menu
for selected text. Cut and Paste are available in Source and editable feedback
fields, never on the rendered document. Review offers one feedback action for selections and sections, plus
a circular plus button at the end to extend the document. The circular revision
button above the document accepts whole-document direction: a name correction
changes only relevant references; a requested rewrite can rework the whole
document. Both require proposal review and approval.

The header’s **Find in document** button and ⌘F/Ctrl+F search rendered document text
in Read and Review, with highlighted matches, counts and next/previous navigation. Source uses the native
VS Code text editor, including Find/Replace, selection, Cut/Copy/Paste and undo.

**New Markdown Document** in the command palette asks for a name and creates a
blank file in the connected cluster through the Materializer, then opens Review.
The progress notification says where the creation is ("Saved; waiting for its
Files entry" while the Library catches up) and can be stopped. Stopping never deletes a file that was
already made: it stays in Files, and the editor opens it when it is already in
Files at the moment you stop. A name is a file name, not a path: a name with a
slash is refused, one that is only an extension (`.md`) is refused as you type,
and the cluster adds the `.md` itself, so `Plan` and `Plan.md` both make
`Plan.md`. An empty document offers **Describe document**
and **Write in Source** instead of the revision and extension circle buttons.
Describe the content, add it to review, then propose and approve the draft.
While preparation is running, the empty state opens that existing review;
it does not start another generation. Read keeps creation behind **Start in Review**.
**Insert Image into Markdown** in Source uploads a PNG, JPEG, GIF, or WebP (up to
8 MiB and 24 million pixels) to the same cluster and inserts its Markdown link with an accessible
description. Save the document to retain that link in its version history.
Images stay in Files if you later remove their link; removing text never deletes
an attachment. Local documents can display images within their own directory.

Read and Review support CommonMark text blocks and inline formatting, fenced
code, tables, strikethrough, read-only task lists, footnotes, and images. Heading
links and footnote references move focus to a highlighted destination. Repeated
headings receive numeric suffixes (for example, `#methods-1`). Raw HTML remains
escaped; embedded scripts, arbitrary iframes, math and Mermaid rendering are not
enabled. Markdown dialect extensions are not all interchangeable.

**Version history** opens retained versions without replacing the current head.
Choose a version, preview it, then **Start branch** to create a separate Markdown
document with its own history and a durable link to the exact parent revision.
History loads earlier pages on demand. Initial generated content is retained
before its first edit; versions not retained by older releases cannot be recovered.

Unapplied feedback, section or document extension requests, and personal notes
have a **Delete** trash icon and an inline confirmation. Applied feedback and
extensions remain in review history and cannot be deleted. Declined items remain
removable, including after other items from the same review were applied. Deletion removes the
request and its highlight without editing document content. Only its author may
delete it. If it belongs to a running review, confirmation stops that proposal;
other requests remain saved and can be proposed again. Deletion is unavailable
while approved changes are being applied. A deleted request cannot be restored by a delayed submission or
applied from an older editor or approval. The internal receipt remains for
idempotency and authorship history; it is no longer an active annotation.

**Add note** creates a personal passage annotation, available in Read and Review.
The header’s Notes button opens a separate panel; passage markers show note
previews on hover and open the note on click. Unchanged, unambiguous passages
keep their markers after edits; otherwise the note remains listed as belonging
to an earlier version. Notes reuse document annotations with an explicit purpose,
are visible only to their author through this surface, and are rejected as AI
revision input. They do not enter the standalone MemQLOS notes list.

 **Markdown Split View** remains
available in the editor title and command palette. These views share one VS Code
document, including unsaved changes. Save before adding shared feedback. Local files remain local; opening
one never silently uploads it or starts another Cockpit backup process.

In the feedback composer, **Attach images or Markdown** adds `.md`, PNG,
JPEG, GIF, or WebP references. Describe how to use them: an image can inform the
change or be inserted with a caption, and a Markdown file can supply reference
material. Uploaded files appear beneath the feedback, with removable references
and image previews. Removing a reference leaves its uploaded file in Files.
Attachments stay with an unfinished feedback draft; saving or applying still
requires an explicit action.

Each request accepts up to eight attachments totaling 16 MiB. Images are limited
to 8 MiB and 24 million pixels each; UTF-8 Markdown references to 32 KiB each and
64 KiB combined. Access, saved version, and content hash are checked before
analysis and approval. Attachments do not grant access to private files, and
personal notes do not become AI inputs. The DSL analyzes image bytes through the
shared vision route, then gives the resulting observations and Markdown content
to the revision harness as untrusted references. Its `fast` level uses an
available vision-capable model; this works with the locally installed Qwen3.5
4B. No additional model download or paid provider is required when that local
route is available. Human approval still governs insertion into the document.

The review panel separates **Requests**, **Changes**, and **History**. Requests
holds unapplied feedback and extensions; requests from an older version are
labelled **Not applied** and need a new selection before they can be proposed.
Changes holds the current proposal, its summary, comparisons and decisions.
History lists saved versions newest first. Open an entry to inspect its recorded
requests, open its saved document, or compare its exact saved bytes with the
previous version. The latest completed proposal also retains its accepted-item
comparisons and authorship. Declined items never appear as applied changes.
Completed work leaves the current proposal view; status polling preserves the
chosen tab, decisions, drafts and expanded explanations. Additional direction is cleared
after its review is applied, while failed attempts retain it for retry and different
unsent guidance is preserved. The header's history
control opens this same History tab while in Review; Read retains version browsing.

Review each proposal with **Accept**, **Decline**, or **Modify with AI**, then
choose **Apply accepted**. Linked edits, such as moving a passage, share one
decision. Modifying an item preserves the other proposed items and their
decisions. The DSL workflow uses the harness for evidence collection when the
feedback calls for research, then prepares exact replacements for human review.
Ordinary research tries an available subscription app first, with the existing
router's app fallbacks for unavailable apps or exhausted usage. A bounded local
evidence assessment checks coverage, source links and support for the requested
claims. Local headless research fills identified gaps or takes over when apps
are unavailable; it reuses the reports instead of restarting discovery. This
assessment is a planning check, not independent source verification. Explicit
independent corroboration, conflicting studies, systematic evidence reviews or
consequential evaluations can select full parallel app/local research. Document
length or elaborate Markdown formatting alone does not select that path. App
failure stays recorded and does not by itself stop the goal; unavailable or
unrecognized assessment output conservatively invokes local research.
When the evidence stage retries, its DSL reuses completed app research from the
same immutable request, including across replicas; a failed sibling does not
spend the subscription quota again. An unchanged retry checks up to 20 recent
owned requests and uses the latest completed receipt, so an intervening stopped
attempt cannot hide earlier evidence. Changed feedback starts fresh research.
Unchanged text and formatting are preserved by default. **Show in document**
keeps the target highlighted; expanded explanations survive status updates.

In the MemQL browser editor, the **Dictate** microphone icon in feedback, extension and per-item
modification composers uses Ask's
microphone capture and authenticated transcription stream. Browser microphone
permission is requested on first use. Stop to finish transcribing, edit the
transcript, then add it to review. Nothing is submitted automatically. Closing
the view, switching to Read or changing the connection cancels capture. Ordinary desktop VS Code
does not expose this capture adapter, so its feedback composer remains text-only.
The cluster must offer an eligible speech recognition model: a running Whisper
endpoint also needs its Cockpit worker registered, connected and allowed to
serve that model. Text-model readiness alone does not establish dictation readiness.

The immutable approval records human feedback separately from proposed text,
the measured provider/model calls behind each item, the exact accepted subset,
and the source revision. A modified item gets its new attribution while retained
items keep theirs. Existing document/file version history remains the source of
earlier authorship; this does not infer missing model identities for imported
or historical content.

The reading view uses an HTML-disabled Markdown renderer and does not fetch
remote images. Links open only after a deliberate click. Shared comments require
a connected MemQL file; local review drafts are not presented as synchronized.
Before accepting a new comment, the cluster verifies the selected source lines
against the saved UTF-8 document (up to 2 MiB), under the same version lock as
saves. Stale or fabricated passages are refused. Retrying a saved comment after
a lost response returns its receipt, even if the document has since changed.
The current comment list shows the newest 500 records and reports when more are
stored. Applying feedback automatically is not enabled by adding a comment.

**New Email** opens a page for the organization. Choose Confirmation, Letter,
Article, Spotlight, or one of the organization’s saved layouts, and name the
email. **Start from the layout** makes an editable copy. To have MemQL write it,
describe the email, add references, choose which pictures to use, and select
**Write it**. The subject, preheader and content blocks are written into the
layout; brand blocks such as the logo, signature and footer stay intact.
Closing the page keeps the writing running. Open New Email for the same
organization to resume it; **Cancel** stops it and keeps your draft.

References can come from this computer or MemQL Files: PNG, JPEG, GIF, text,
Markdown, HTML, CSS, JSON, CSV, SVG or ZIP, up to 64 files and 16 MiB in total
(including expanded ZIP content). Pictures used in the email are selected
separately from visual references: up to eight, totaling 1 MiB. Each picture
must be at most 24 million pixels. An email document is limited to 2 MiB.
Uploaded references remain in Files when a later step is cancelled.

The email editor’s **Design**, **Source** and **Split** views share one buffer,
including unsaved changes. Design shows the cluster’s rendered email at desktop
or mobile width, or as plain text. Select a block in the preview or outline to
edit it; move, add and remove blocks from the outline. Choose pictures from
Files or upload them. **Theme** changes the email’s colours and fonts;
**Preview with** supplies sample personalization without changing the email.
Design requires a connected cluster; Source works offline. Emails written in
HTML retain their rendered preview and editable source.

**Publish** saves the file and makes it a template in the Email app for its
organization. Publishing the same file again updates that template. Resolve
any issues shown before publishing. While MemQL is writing an email, the
document is read-only and the bar shows how long it has taken; **Cancel** stops
it, and a failed writing shows its reason with **Retry**. Local files use **Save to MemQL**
first, preserving the bytes and organization choice and opening the saved copy.
Publishing never sends a message. Editing a published template returns it to
draft; concurrent edits require comparing with the latest revision.
Plain-text emails remain supported with an empty `htmlBody`.

**Export to the package** (the email editor's title menu, or the command
palette) writes a published template into the open package's `email/` folder:
`email/templates/<slug>.email.json` with its pictures beside it, the files a
deploy of that package brings back. The package is the workspace folder whose
root holds `memql-package.yaml`, chosen when there are several; the editor
lists every file before writing and never commits. When a deploy left a newer
version of a template's file waiting, the editor says so once; on the template
itself the bar offers **Use it** and **Dismiss**, and a Library file published
as that template says to decide in the Email app.

A package's template file opens in the email editor too:
`email/templates/<slug>.email.json` in a folder whose root holds
`memql-package.yaml`. It keeps its `"name"` and optional `"purpose"` first, and
the preview reads it as a deploy does: its `file:` pictures from the package's
`email/` folder, judged under its purpose, and a picture a deploy would refuse
is named before the preview. The bar says **In the package** and offers nothing
to publish: deploying the package brings the email to MemQL, and Save keeps it
in the package. **Upload** writes a picture beside the file, in
`email/templates/<slug>/`; **Choose from Files** is not offered, because a
Library picture means nothing on another cluster. These files are checked
against `media/package-email.schema.json`, the email schema with the two keys.

The Email app keeps templates, campaigns, automations, audiences and delivery
results. Browser VS Code is the default; the Files editor preference can select
installed VS Code or Cursor. Queued sends keep a copy of the reviewed template,
so later edits do not change an in-progress campaign.

In **Review**, select a passage and choose **Feedback**, use the feedback icon
beside a heading, or press Ctrl/Cmd+Alt+M. Describe what you want; the DSL-driven
harness infers additions, revisions, deletion, moves and research from that
request. Selecting a section supplies context without forcing an operation.
**Extend document** at the end also starts a request without a selection. Unfinished notes stay attached to their selection across view
changes; if the source changes, their text is preserved and must be reselected.
Both composers use **Add to review**. The **Requests** list uses labeled
**Included / Excluded** switches to choose what enters the next proposal; a
previous completed review is collapsed. Submitted requests become read-only
and appear beside their corresponding changes, without inclusion controls.
**Propose changes** generates the same before/after review and
approval controls for passage feedback and standalone extensions. Overlapping
status reads cannot let an old completed request hide a new proposal.
Reopening an editor restores the latest owned request from a DSL lookup in
MemQL, even when the browser has an older saved receipt. Request ordering uses
admission time, so later heartbeats on an older review cannot displace it.

Choose up to 100 current notes and **Propose changes**. This starts a bounded
AI revision against the exact saved Markdown source, up to 128 KiB. The DSL
`reviseLibraryDocument` template orders source capture, harness evidence gathering,
the named revision prompt, validation, human review and application. The native capabilities enforce
ownership, source revisions, unambiguous non-overlapping replacements, exact
approval and versioned storage. No generation-specific metadata is required:
imported Markdown uses the same source, quote, context and position anchors.

The review panel shows the original and proposed text for every affected
location, including both ends of a move. Location links scroll to the affected
passage without closing Review; proposal links use the actual insertion location,
even when the request started at the document end. At narrow widths Review
becomes a bottom panel, keeping the document reachable above it. **Compare full document** opens a
read-only diff. **Apply accepted** resumes the same Nexus job and saves a new
version containing only accepted items; declined items are excluded. Preservation is the default:
people can say "Rename this to Draft Exchange" without asking to retain bold
formatting, surrounding descriptions or other items. The DSL prompt requires
minimal changes and a check that every difference serves the feedback. Native
application copies unaffected bytes and matching context from the saved source.
Explicit document-end extension requests also enforce insertion-only changes;
addition-only feedback follows the preservation contract in the DSL prompt. Additions default to
the selected section or passage, or append when started at the document end.
Instructions can direct an addition elsewhere, such as question time after lunch
in a schedule. The button's location does not constrain the insertion point.
Requests can also delete, rearrange or extend content. The
panel follows progress and refreshes a clean editor after application, while
preserving unsaved local edits. Invalid or ambiguous AI output fails without a
write; a failed or declined attempt can be submitted again.

Opening a document and saving notes do not start AI work. Approval is tied to
the exact proposal and source revision; intervening edits or revoked authority
refuse the save. Repeated submissions and decisions recover existing receipts,
and resumption on another replica reuses the journaled AI result. Feedback-driven
revision currently supports Markdown; email composition uses separate controls.


Unexpected errors throughout Productivity Tools use a short message and a
troubleshooting reference. **Show details** reveals it: in a notification it
opens the **MemQL Productivity Tools** Output channel, which holds the reference;
in a panel it shows the reference beside **Copy reference**. Search that reference
in **MemQL OS → Logs** to find the technical error and related backend events.
Logs access keeps its existing permissions. File-save errors include the
reference in the native VS Code notification. When offline or when cluster
logging is unavailable, the Output channel retains the same reference locally.
Diagnostic messages redact credentials; polling errors are deduplicated and
logging never retries the failed user action.

Review distinguishes an automatic retry from a paused preparation. Details stay
expanded across status updates and disappear when the request recovers. The
harness can stream a completed answer followed by a small explicit completion
marker, avoiding a long answer buffered inside tool arguments. Unmarked text,
missing answers, questions, and completion mixed with side-effect calls retain
the existing validation and human-review boundaries.

Document loading and active whole-document requests use a theme-aware skeleton;
passage requests mask only their exact rendered selection. End-of-document
extensions reserve space for their skeleton before the circular plus control;
the control stays below the pending content at every viewport width. The saved
text stays unchanged until approval. Placeholders stop for human review, pauses and errors.
Content uses a short reveal transition, respecting reduced-motion preferences.
Source and feedback mutation controls are disabled during an active revision;
Read, copy, notes, review navigation and cancellation remain available.

The DSL opts document composition into `ai(progress: true)`. Public model output
is recorded as throttled, bounded work-journal snapshots. The editor renders
only replacement Markdown strings as an explicitly unapproved draft; incomplete
JSON escapes wait for the next chunk. Remaining content keeps its skeleton while
running. A pause or failure retains the partial draft with an incomplete label
and stops the shimmer. Read mode continues to show the saved version. No extra
model calls are made for progress, and generation still requires approval to save.
