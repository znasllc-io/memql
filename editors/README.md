# MemQL editor extensions

MemQL separates editor connections, productivity, and machine operations. Both extend Visual Studio
Code and compatible editors such as Cursor. Both have useful offline features;
connecting to MemQL adds shared state, authorization, and execution.

| Product | Responsibility | Offline | Connected |
|---|---|---|---|
| **MemQL** (`vscode/`) | Cluster lifecycle, connections, authentication, and development | MemQL language support, local source editing | Install a local cluster where the editor host supports it; select and sign in to a cluster; inspect, author, and run MemQL constructs |
| **MemQL Productivity Tools** | Documents, emails, PDFs, and review | View and edit supported local files; edit emails in Source | Open and save MemQL files with revisions; write, design and publish emails; store comments and suggestions; request human approval before starting work to apply suggestions |

The existing extension owns the selected cluster and its authenticated
connection. Productivity Tools consumes that connection through a versioned
extension API. It must not keep a competing cluster selection, duplicate
credentials, install clusters, or become a second MemQL language extension.
Both extensions use the same MemQL icon and have distinct names and packages.

The shared editor sign-in admits readers and writers, as well as management
roles and assignable custom roles. Connecting never elevates a role: document
reads, saves, comments, DSL authoring, and deployment operations remain guarded
by backend capabilities and row access. Readers may view authorized documents;
writers may edit and comment where granted access. Productivity Tools does not
require making its users developers.

## Cockpit owns the machine

[MemQL Cockpit](../cockpit/README.md) is the fleet
worker runtime and cluster CLI. It owns machine enrollment, the worker
connection, local tool execution, local app/model access, watched-folder
backup, its local transfer spool, and its backup ledger. The extensions must
not install a second worker, scan folders, create a background backup loop,
or mutate worker enrollment as a side effect of selecting a cluster.

The main MemQL extension owns the **editor's** selected connection. Selecting
another cluster in VS Code changes editor requests; it does not re-enroll a
machine or redirect an existing Cockpit worker. Desktop cluster installation
creates/manages the cluster; Cockpit enrollment connects a machine to it.
These are separate operations with explicit user actions.

On desktop the core extension and Cockpit share cluster definitions in
`~/.memql/clusters.yaml`. Registry changes use the shared `core/filetxn`
kernel-lock and atomic-replacement contract. The extension's bundled native
helper performs compare-and-swap; a conflict reapplies the edit to the latest
YAML document. Cockpit holds the same lock for its read-modify-write. Unknown
keys survive both writers. The lock file is permanent; deleting it would let
two writers lock different inodes. This requires both updated clients.
Browser VS Code uses profile metadata because it cannot read the machine's
registry. Productivity always consumes the core extension's connection API.

Authentication is **per client**. VS Code uses its SecretStorage and its own
OAuth client. Cockpit uses its own credential store and OAuth client. Neither
client rotates, revokes, or copies the other's credentials. New editor sign-ins
never put access or refresh tokens in the shared YAML. A locked editor secret
store produces an actionable refusal. Old editor token fields can be ingested
and are cleared after custody; Cockpit PATs and credentials are left alone.

| File operation | Owner and behavior |
|---|---|
| Open/save a remote `memql-file:` document | Productivity through the core editor API; one versioned MemQL save |
| Save a local `file:` document | VS Code writes the local file; Productivity does not additionally upload it |
| Back up a watched local folder | Cockpit's existing one-way host-to-cluster pipeline; never writes a remote edit back to the original |
| Browse, organize, download, configure backup | MemQL OS Files app; editing opens VS Code |
| Revision checks, authorization, history, review, jobs | MemQL backend, shared by all clients |

An editor save and a backup share the same version precondition. Large uploads
retain the version observed at initialization and check it again at completion.
A remote edit during upload produces a conflict, not an overwrite. A completion
retry returns the version that upload actually wrote, even after later edits.
No extension starts its own backup queue or bypasses the server's row access.

## Supported hosts

Both extensions must ship a desktop and a browser entry point. Supported
operating systems are **macOS and Linux**. Windows is not supported at this
time. Browser support includes VS Code for the Web on those operating systems;
desktop support includes compatible Cursor installations. This is a support
commitment, not a claim that a web browser can execute native desktop tools.

Cluster installation and other native machine operations belong to the desktop
MemQL extension. Its browser version connects to existing clusters and uses
their remote capabilities. Productivity Tools supports local/offline file
work and connected MemQL work on both hosts, within the browser's file-access
permissions. Packaging, installation instructions, and verification must cover
the two hosts for both extensions; a desktop-only VSIX is not completion.

MemQL owns the underlying files, versions, permissions, campaign records,
comments, proposals, approvals, and jobs. The extension is a client. Saving
must reach the currently selected cluster under the signed-in person's
authority, with conflict detection. Selecting another cluster must invalidate
loaded state and must never redirect a dirty document's save to that cluster.

## MemQL OS boundary

Files remains the browser for files, folders, uploads, and backups. Campaigns
remains the organizer for client organizations, audiences, sender identities,
campaigns, schedules, and results. These apps hand content editing to the
editor; they do not own embedded document, PDF, or email-body editors.
Names, organization selectors, filters, and other record settings remain
ordinary OS controls.

The default is the [MemQL-hosted browser editor](browser/README.md) in a separate
tab, with both extensions included and checked before opening a MemQL file. Its
status bar shows **MemQL tools active** and opens the bundled extensions list.
A setting can
select installed VS Code or Cursor instead. A ZIP is downloaded intact to the
user's machine: opening it never extracts it or loads it as an editor folder.
PDFs belong to Productivity Tools' viewing and editing surface, including
versioned saves to MemQL when connected.

## Appearance and Markdown

Opening a file from OS carries its current light/dark mode and rendered color
pack as bounded appearance metadata, separate from the resource URI. The
hosted browser editor applies it before revealing the workbench. Each new
handoff takes a fresh snapshot; an already-open editor does not subscribe to
OS theme changes. Installed VS Code and Cursor ask once whether to match;
`MemQL Productivity: Os Theme` in Settings can change that choice. High contrast
themes are preserved. Overrides are scoped to MemQL themes, leaving other
themes and unrelated color settings intact.

Markdown uses Source / Read / Review buttons with a selected state reflecting
the current view. Split, in the editor title and command palette, reuses the
source/preview pair, and switching views retains the shared unsaved document. Feedback is available behind its
toolbar button; hiding it keeps the comment draft. Its refresh action stays
inside feedback because comments are fetched on demand, not a live collection.

## Delivery status

This is the owner-approved responsibility boundary, recorded October 1, 2026.
As of December 8, 2026, both extensions are implemented: MemQL (`vscode/`)
and Productivity Tools (`productivity/`). Each has a desktop and a web entry
point. The native pipeline runs the Productivity host suites in desktop VS
Code (1.91.0 and stable) and in VS Code for the Web, on Linux and macOS.

Opening a file from MemQL OS defaults to the [browser editor](browser/README.md)
at `vscode.<domain>`, which bundles both extensions. Desktop VS Code and Cursor
are choices in Files settings. ZIP archives always download intact. Campaigns
hands template content to Productivity Tools and has no inline body editor.
Template publication is a separate, revision-checked action in the editor;
creating an AI draft never sends mail. Markdown has revision-bound comments and
approved revision jobs.

A desktop install uses a VSIX built from this checkout (`make vscode-package`,
and `npm run package` in `productivity/`). Packaging does not publish either
extension to a marketplace.

Not built yet: comment replies and threaded resolution, and comments and
revision jobs for PDFs and email templates. The remaining work is recorded in
[Productivity and campaign workflows](../docs/internal/planning/productivity-and-campaigns.md).
