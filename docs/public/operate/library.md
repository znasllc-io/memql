---
title: The Library
audience: public
status: stable
area: operate
sinceVersion: 0.18.0
owner: znas
---

# The Library

The Library is where a person's own material lives: files they upload, and the
records the assistant keeps for them. It has two halves that are easy to
confuse, so the distinction is worth stating once.

- **`v1:library:artifact` is an INDEX.** One thin row per item, carrying the
  provenance and type spine the Artifacts page lists, filters and sorts on. It
  owns no content at all (memql#693).
- **The content lives on a BACKING row.** Six concepts are promoted into the
  index today: `v1:library:file`, `generatedOutput`, `note`, `todo`,
  `calendarEvent` and `memory`. `file` is the one that carries bytes.

Every read of the index and of `v1:library:file` is gated by
`@rowAuthz(owner="ownerUserId", clusterOwner)`: the row's owner, or a cluster
owner. There is no third answer.

---

## Files

`v1:library:file` is the sixth backing row and the only one with bytes behind
it. It carries `name`, `mimeType`, `size`, `sha256`, `blobUrl`, `source`,
`status`, `summary`, `embeddingStatus`, `trainedIntoDomainIds`, `archived`,
the initial filing (`folderId`), the upload provenance trio
(`uploadedFromWorkerId` / `uploadedFromWorkerName` / `uploadedFromPath`) and
the version pair (`versionNumber` / `versionUploadedAt`, epic memql#4806).

The bytes go to blob storage under `library/{userId}/{fileId}/{name}`, a path
the bff composes: the owner's id from the authenticated caller, a fresh file
id, and the uploaded name with its directory parts stripped -- Azure Blob in
the cloud, Azurite locally. Every version after the first lands under
`library/{userId}/{fileId}/{key}/{name}` with a fresh key per upload, so no
upload can ever write over another's bytes.

**`sha256` is a dedup hint and never an access key.** Knowing a file's hash
grants nothing; every read re-resolves ownership.

**`blobUrl` is the server's to write, and every read holds it to its owner.**
The node reads a file's bytes with its own storage credential, so the path on
the row decides whose bytes come back. `createLibraryFile` is `@serverOnly`: a
client files bytes through `POST /artifacts` or the chunked routes, and the
server's writers create the row through `component/server/libraryfile`, which
refuses a key outside the creator's own `library/{owner}/` prefix. Every
server path that streams a file's bytes -- the content route, document history
and review, skill scripts, Materializer references and templates, campaign
imports, package and site deploys from a Library zip -- refuses a row whose key
is not under its owner's prefix (`core/librarykey`) before it reads a byte; the
content route answers 404, as for any file the caller cannot see. A row written
before the mutation was `@serverOnly` therefore cannot hand over somebody
else's bytes.

**A row names its bytes one of two ways, and every reader opens both.** Uploads
store the storage client's URL. Folder sync stores the bare key,
`library/{owner}/{fileId}/{name}`, and so did the chunked routes before they
stored the URL, so such rows exist and none needs rewriting. The storage client
opens a bare key as written in the installation's one container
(`MEMQL_AZURE_BLOB_CONTAINER`), and the check above judges exactly that key. A
bare key names no container of its own, so changing that setting strands those
files until their objects move with it.

The clients read one fact from the shape: a `failed` file with no URL is an
upload whose bytes never landed. A one-shot upload storage refused keeps its
intended key on the row for diagnosis. Files and the editor say the upload did
not finish and offer no download, and the content route answers 404 because
storage has nothing there. A failed analysis leaves the URL in place, so that
file stays readable.

**The MemQL copy is independent and durable** (memql#4781, design D12). A file
uploaded from a machine survives that machine's deletion of the original and
survives the machine disconnecting; archiving in MemQL never touches the
origin. This is the invariant the future watched-folder backup builds on, and
it is why the copy here is deliberately NOT a data-origins mirror: a mirror
reconciles deletions, a backup retains and flags.

### Uploading -- `POST /artifacts`

Multipart, field `file`, with optional `name` and `labels` (comma-separated).
Bearer-authenticated, and the actor owns the result. Answers
`201 {artifactId, fileId}`.

**Any MIME type is accepted**, sniffed when the client does not say. An
unknown type is stored opaquely, never executed, and goes straight to
`status: ready` with no chunks.

The one-shot route also accepts `folderId` and the provenance trio
(`uploadedFromWorkerId` / `uploadedFromWorkerName` / `uploadedFromPath`) as
form fields -- see Upload provenance below.

**Two caps apply, and their refusals name their numbers.**

- `MEMQL_LIBRARY_MAX_UPLOAD_BYTES` (default 4294967296, 4 GiB) caps one
  FILE -- a one-shot body, or a chunked session's declared size. Over it is
  `413`. On the one-shot route enforcement is two-layer so a client's
  `Content-Length` stays a claim rather than the limit; on the chunked path
  the declared size is checked at init and the staged bytes must EQUAL it at
  complete. A value that is set but unparseable or non-positive falls back
  to the default: an unbounded upload route is the one outcome a
  misconfigured cap must never produce.
- `MEMQL_LIBRARY_USER_QUOTA_BYTES` (default 107374182400, 100 GiB) caps one
  USER's whole Library: stored file bytes -- **archived files keep counting;
  retention is real** -- plus the declared sizes of their open upload
  sessions, plus the new upload. Over it is `507`, naming the would-be total
  and the quota. It exists because a per-file cap alone cannot stop one
  person filling the account.

This is one of the documented HTTP exceptions to the gRPC-first policy. It is
an **authenticated** route, so it appears in none of `PublicPaths()`,
`HandlerAuthorizedPaths()` or `SelfAuthenticatedPaths()` -- exactly the class
`cmd/frontdoorpaths` exists to route.

### Chunked resumable uploads -- `POST /artifacts/uploads`

Files past the one-shot threshold arrive as sessions over Azure block-blob
staging (memql#4782, design D8): open a session, PUT 16 MiB chunks,
commit.

| Route | Purpose |
|---|---|
| `POST /artifacts/uploads` | Open a session: `{name, size, mimeType, folderId, labels, uploadedFrom*}` answers `201 {uploadId, chunkSize}`. The quota check and provenance verification happen HERE, before anyone streams gigabytes |
| `GET /artifacts/uploads/{id}` | The staged-chunk inventory -- what resume reads: `{uploadId, status, size, chunkSize, staged: [{n, size}]}` |
| `PUT /artifacts/uploads/{id}/chunks/{n}` | One raw chunk (16 MiB constant), streamed to a staged block. `n` runs 1..ceil(size/chunkSize); out-of-range is refused, so staging is bounded by the declaration. Re-staging the same `n` replaces it, which is what makes retries coordination-free |
| `POST /artifacts/uploads/{id}/complete` | Verify staged bytes == declared size (a mismatch is `409` and the session STAYS OPEN), commit the block list in order, create the rows, answer the one-shot's own `201 {artifactId, fileId}`. Completing a completed session answers the same ids with `200` -- the kill-after-commit resume case |

Three properties are load-bearing:

- **Replica-agnostic by construction.** The session row lives in the graph
  and staged blocks live with the blob, so ANY bff serves any chunk and
  completes any session. No replica holds session state in memory; a test
  completes one upload through two independent handler instances.
- **The session row IS the per-chunk authorization.** Every route resolves
  it under the caller's own actor, and row admission is the owner check --
  "not yours" and "not there" are one `404`.
- **No sweeper.** An abandoned session's staged blocks garbage-collect on
  Azure's ~7-day uncommitted-block clock; the row is inert. Clients purge
  their local resume records on the same clock.

`sha256` on a chunked file is stamped by the ANALYSIS pass, which streams
the committed blob once -- the handler never held the whole file. Until the
pass runs, the field is absent: "not measured", never "no hash".

**A file uploaded before the routes stored the URL reads back like any other,
and its analysis is not redone.** The pass could not open its blob then, so it
marked the file `ready` with no hash, no summary and no extracted text. Nothing
runs the pass on such a file again, because that spends model calls nobody asked
for: its hash stays absent and its text stays out of search until a new version
is uploaded.

### Exporting -- `GET /artifacts/{id}/content`

One route exports the whole Library.

- A **file** streams its bytes with `Content-Type`, `Content-Length` (from
  the ROW, not from buffering), `Accept-Ranges: bytes` and
  `Content-Disposition: attachment` -- constant memory through the bff, and
  a single-range `Range` header answers `206` with `Content-Range`
  (memql#4782, design C5). An unsatisfiable range is `416`; a malformed or
  multi-range header is ignored and the full body served, which RFC 9110
  permits.
- A **note**, **generated output** or **memory** renders its body as
  `text/markdown` or `text/plain` with a filename derived from the title.
- A **todo**, **calendar event**, **document** or **live source** has no body
  this route can render and answers `404`.

Ownership is re-checked per request, on the index row **and separately on the
backing row**. A denial is `404`, never `403` -- the same answer as "nothing
to export", so the response cannot be used to probe for rows.

There are **no redirects and no signed storage URLs.** Bytes come through the
bff. This design adds none.

### Uploads and folder backups

An ordinary upload creates an independent copy in the Library. Its host path is
not retained, and subsequent changes or moves on that machine do not update it.
Use **Upload new version** to replace an explicitly selected file while keeping
its history. Verified machine attribution can still identify who produced it.

Folder backups are a separate, explicit arrangement in **Files → Backups**.
Use **+** to choose a paired machine, an allowed directory, a Library destination,
and an interval in minutes, hours or days. New backups default to daily; existing
backups keep their five-minute interval until edited. Paused backups do not run.
When a machine comes back online, missed runs become one catch-up run. Files
already copied remain available when a backup is stopped.

Cockpit includes `backupWatchId` on backup uploads, alongside the machine and
source path. The server verifies that it names an active, caller-owned backup
on that machine and that the file is inside its directory before storing bytes.
Only these uploads retain paths and use machine/path matching for automatic
versions. Chunked sessions retain this authorization reference across cluster
nodes and recheck it before completion. The machine’s local backup policy still
controls filesystem access. No upload or backup operation writes to its source.

### Versions

A file can be replaced in place. The person **names the target** -- from that
file's own inspector, or with `targetArtifactId` on the upload -- and the
result is a new **version** of the same artifact: the same row in the Files
list, the same id, the same folder, the same labels, the same client tags.
What was there is **superseded**, never overwritten. Nothing this epic does
destroys bytes.

**The current version is the file row; every superseded one is a
`v1:library:fileVersion` row.** That split is the design (epic memql#4806,
design D1) rather than an implementation detail, and it is why the artifact
index, the content route and the analysis pass all still read exactly one row:
`sourceConceptRef` is written once at promotion and never re-points, so the
index's derived id and `libraryArtifactBySourceConceptRef` are untouched.

- **Uploading a version** -- `POST /artifacts` with `targetArtifactId` in the
  form, or `POST /artifacts/uploads` with `targetArtifactId` in the init body.
  Both answer `{artifactId, fileId, versionNumber}`, and both keep the ids
  they were given. The chunked path gates the target at INIT, before any
  chunk is staged.
- **Three refusals, all before a byte is stored.** A target that is not the
  caller's is `404` (the same answer as "not there", for the reason every
  refusal on these routes gives). A target backed by something other than a
  file is `400`, with a sentence saying that a document is versioned by
  editing it. Over quota is `507`.
- **Reading a version** -- `GET /artifacts/{id}/content?version={n}`. Omitted
  means the current one, which is what every caller written before versions
  sends; naming the current version's own number serves the same bytes with
  the same headers and the same `Range` support. A version the caller may not
  see does not resolve, and answers `404`.
- **The list** -- `libraryFileVersionsForFile` returns the superseded versions
  newest-first, paged at 200. The head's own `versionNumber` says how many
  versions exist, so a client that received fewer rows than that can say so
  rather than showing a prefix as if it were everything.

**Every version is a full citizen.** It re-runs the analysis pass on its own
bytes, carries its own verified `uploadedFrom*` provenance (never inherited --
a file first pushed from a laptop and later replaced from a browser has one
version that names the laptop and one that names nothing), keeps its own name,
size, hash and summary, and lands with the same arrival cue any other change
does.

**The quota counts every version.** Retention is real: superseded bytes are as
real as current ones, and a quota that ignored them would refuse a person
using numbers they cannot see anywhere. The `507` sentence says so.

**A version's `sha256` can be absent, and absent means "not measured yet".**
A chunked upload's handler never holds the whole file, so the head lands
without a hash and the analysis pass stamps it after streaming the committed
blob. Readers render a dash, never an error -- and the supersede writes that
blank EXPLICITLY, because leaving the previous version's hash in place would
be a false integrity claim rather than a missing one.

**What is not here.** No content diffing and no diff viewer; no restore-to-an-
earlier-version (download it and upload it as a new version, which keeps the
history honest); no automatic same-file detection for browser uploads --
identity is explicit here, and key-matched in the watched-folder epic (#4783),
which uses this same mechanism rather than a second one.

### Reading saved text

Two builtins read a saved file's current text, and both authorize every file
the same way: the row is read as the caller, read again under the file's
version gate so the row and its bytes are one version, and held to text
types. No bytes are fetched before the row is admitted.

- **`libraryReadFile(fileId)`** returns one file's current text, up to 2 MiB.
- **`libraryReadFileExcerpts(files, patterns, maxBytes)`** returns bounded
  excerpts of up to eight files under one budget of at most 64 KiB and at
  least 1 KiB for each file; a smaller budget is refused, because a share too
  small for its omission markers could come back empty. `files` is a list of
  `{fileId, label}`, and each result echoes its `label` (at most 200 bytes)
  and answers with the bare `fileId`. `patterns` are 1 to 32 RE2 expressions
  of at most 256 bytes each, compiling to at most 1,024 instructions together,
  each matched against the first 4 KiB of a line. A file that fits its share
  comes back whole (`complete: true`), byte for byte apart from NUL and
  invalid UTF-8 repairs. A longer one keeps its first lines, the earliest
  matching lines with three lines before and twelve after while its budget
  lasts, and its end; `matchedLines` counts every matching line, kept or not,
  and each omitted range is one marker line such as
  `[... lines 121-4812 omitted ...]`. Colour codes (CSI escape sequences) are
  ignored when a line is matched and removed from every kept line. A kept
  line over 2 KiB is cut, and at most the first 64 MiB of a file is read
  (`scanCapped`). Files are read in ascending size, so a small file returns
  whole and the larger ones share what it left. The version gate covers the
  row reads and is released before a file's bytes are read.

  A file reports `unavailable` in its own entry, without failing the call,
  when no later attempt could read it: the caller cannot read the file
  (`libraryReadFile`'s sentence), its stored key is outside its owner's
  Library, its stored bytes are gone (a retired log, or a blob storage no
  longer has), or the call's two-minute scan deadline stopped it. Any other
  storage failure fails the whole call with a sentence the work failure path
  retries, and the cause is logged with the file id.

Neither builtin masks secrets: a pipeline step's log is masked when it is
captured, and any other file is the caller's own. The failed-run diagnosis
reads its evidence with `libraryReadFileExcerpts`.

---

## Folders

The Files app's tree is the **Drive model, not POSIX** (memql#4781, design
D3): `v1:library:folder` rows plus a `folderId` pointer on the index. Ids,
never path strings. Sibling name duplicates are allowed -- a folder is a
collection, not a namespace -- so there is no uniqueness machinery and no
rename conflict. A move is one row update; a rename touches nothing else. No
permission tree exists: row authz is unchanged, and a folder confers nothing.

- **Writes:** `createLibraryFolder`, `renameLibraryFolder`,
  `moveLibraryFolder`, `archiveLibraryFolder`, `deleteLibraryFolder`, and
  `moveArtifactToFolder` (a read-merge, so labels and archived survive a
  re-filing untouched). All client-reachable; ownership is stamped from the
  actor.
- **Reads:** `libraryFolders` (the whole owner tree, unbounded on purpose --
  the client-side fold needs every row at once) and `libraryFolderById`.
  Every one of them, the Bin's `libraryArchivedFolders` included, carries the
  `isNotDeleted` trait, so a deleted folder leaves all three at once.
- **Live:** `graph.node.created/updated.v1:library:folder` carry broadcast
  routing rules, so the tree moves under a watching browser with no engine
  work per surface.
- **The index is the organizational truth.** `file.folderId` is the initial
  filing only; after promotion, moves update the index and never chase the
  backing row.
- **Depth (12) and cycle refusal are the client's in v1** (design D11); the
  client's tree fold is cycle- and orphan-TOLERANT anyway, rendering a
  violating folder at root with a marker, so a bad write degrades the
  picture without breaking it. Server-side cascade + integrity guard is a
  recorded hardening follow-up.
- **Archive is client-driven and children-first** (design B5): contents via
  `archiveArtifact` (whose automation archives backing files), then folders.
  Idempotent under interruption -- re-running archives the remainder.
- **An empty folder is DELETED, not archived.** A folder with no file
  anywhere beneath it -- itself empty, or holding only more empty folders, at
  any depth -- takes `deleteLibraryFolder` instead of
  `archiveLibraryFolder`, and the walk decides that per folder, the one being
  acted on included. Archiving an entirely empty tree therefore deletes all
  of it and archives nothing.

  The rule follows from what archiving is FOR: getting something back later.
  An empty folder tree has nothing in it to get back, so archiving one leaves
  a row in the Files rail's Bin and in the Bin app that answers no question anybody
  asked, sitting among the files that genuinely are waiting there. Deleting
  it is still a soft delete -- the row survives, because the engine is
  append-only -- but every folder read excludes it, so it is gone from the
  tree, from Archive and from the Bin together.

  **The predicate is over ALL artifacts, archived ones included.** An
  archived file beneath a folder is still a file somebody can restore, so the
  folder above it archives like any other. That is also what keeps a resumed
  walk consistent: the contents phase runs first, and leaves exactly that
  shape behind.

  **Nothing restores a deleted folder.** `restoreLibraryFolder` clears
  `archived` and deliberately never touches `deleted` -- a row every read
  excludes is a row nothing can name, and bringing an empty folder back would
  restore the noise the rule exists to remove.

---

## Sharing a file

A person shares **one file** with **one other person** -- or **one group** --
on the same cluster for **1, 7, 10 or 30 days**, or **until a date** at most
**90 days** away (groups and dates since Nov 20 2026). The recipient sees it under
*Shared with me*, and may **view** it, **download** it and **save a copy** of
their own. They cannot rename, move, delete or share it onward. The sharer sees
who has a file and can stop sharing at any time. Expiry, a stop, and the sharer
archiving the file each end access at once. Files only; there is no folder
sharing and no email.

**Who may share.** Every rank, viewers included: the part
`execute app:files/share` is seeded on all five roles, so a grant can take it
from one person or group without closing their Files app.

**Who may be picked** is `libraryShareDirectory()`: one row per person,
`{userId, displayName}`, never an email and never the caller, then one row per
group, `{groupId, displayName, members}`. A holder of `read principal` (owner,
developer, admin by seed) is offered everyone active on the cluster and every
active group, custom ones included. Anyone else is offered the active people of
their own **organization** -- those holding an active membership in an active
group of kind `account` that the caller is also an active member of -- and those
organization groups; custom groups do not count, because they can cross
organizations. Anyone else is also offered the cluster's **staff** -- every active
person whose role is cluster-wide (not scoped to one account) at admin rank or
above -- by name only (Nov 22 2026), so that a client's person who receives files
from the primary account can send one back. Staff no longer stand in every
account (client approval), so a file recorded under a client account still goes
only to staff that account has added ([below](#a-clients-file-stops-at-the-client-boundary)).
A group share still reaches only that group's real members. For primary staff,
the people the client boundary judges, a group tied to a client account is that
client's data: it is offered, counted and named only when they are in that
account, and the people offered do not change
(`TestTheShareDirectoryNamesNoGroupOfAClientTheCallerIsNotIn`). Anybody else (a
client's own people, a role scoped to one organization, the operator credential)
is offered every group they were offered before client approval
(`TestTheShareDirectoryIsAsBeforeForPeopleTheBoundaryDoesNotJudge`).
`libraryShareDirectory(groupId)` answers the people a share with
that group would reach: its active members other than the caller, and nobody
for a group not offered. It is Fleet's directory (`fleetShareDirectory`)
narrowed to the organization, from the same code
(`component/memql/library_share_directory.go`).

**A group share and membership changes.** A group share reaches the group's
active members (never the sharer) **when it is shared or renewed**, recorded on
the share as `memberUserIds`, each told by a notice of their own at
`<shareId>-<member>`. Every access requires the caller to be on that list
**and** still an active member of the group, asked of the cluster's membership
resolution (the one every capability gate uses). So someone **removed** from the
group is refused at once (their notice stays until the share ends or is
renewed, and opening it is refused), and someone who **joins later** is not
reached until the sharer shares with the group again: that renews the share,
tells the newcomers and ends the notices of those who left. Access never widens
without the sharer acting. Tested in `TestFileSharingBetweenRanksDB`
(`GroupShareFollowsMembership`).

**When it ends.** `days` (1, 7, 10 or 30) or `until` (an RFC 3339 instant;
the Files app sends the end of the picked day in the sharer's time zone), never
both. A date must be after now and at most **90 days** away; the share's `days`
is then the whole days to it, rounded up. Ninety days is the longest hand-off
the team described (a client's campaign assets) and keeps every share, and the
lists that compare against the clock, short-lived.

### A client's file stops at the client boundary

A file recorded under a client account is that client's data (client approval;
[the client boundary](auth/access-model.md#the-client-boundary)). The account is
the one the engine reads off the file's index row and its file row
(`RecordedAccountOfRow`), never one the share or the request names, and the
question for each recipient is the one a read of theirs would ask
(`PersonMayReadRow`; `TestWouldTheBoundaryLetThisPersonReadThisRow`). Every
question is asked before anything is written, so a refused share leaves nothing
behind.

- A file that records no account, or only the primary account, is shared as
  before (`TestAFileOfNoClientAccountIsSharedAsBefore`).
- A direct share of a client's file with a primary person that account has not
  added is refused, naming them (`TestADirectShareOfAClientsFileWithSomebodyOutsideIsRefusedBeforeAnythingIsWritten`).
- A group share leaves such a member out, and is refused when nobody is left
  (`TestAGroupShareLeavesOutTheMemberWhoIsNotInTheAccount`,
  `TestAGroupShareWithNobodyInTheAccountIsRefusedWithNothingWritten`). Renewing it
  ends the notice of a member the account removed since
  (`TestARenewedGroupShareEndsTheNoticeOfAMemberTheAccountRemoved`).
- A read that fails refuses the whole share
  (`TestAFailedReadRefusesTheShareWithNothingWritten`).
- A Viewer of the account receives it: each recipient's notice is the server's
  bookkeeping in their name, filed under the file's account and marked as
  unattended work for it (`TestAViewerOfTheAccountReceivesTheShare`).
- Opening the file, and saving a copy, ask again, so a recipient the account
  removes is refused from their next open. Their notice stays listed until the
  share ends (`TestASharedFileStopsOpeningWhenItsRecipientLeavesTheAccount`).

Nobody the boundary does not judge is refused anything new here: a client's own
people and the cluster acting for itself share and open as before.

Limits. Once account recording is on, a primary person outside a client account
cannot share a file of their own that is recorded there, because the new share
row would be filed under that account; renewing a share they made earlier still
works (not tested). An explicit share does not cross the boundary as the
account's consent for one file; whether it should is for the owner to decide.
Every share, and every open or save of a shared file, reads both rows' accounts,
then each recipient's stored role and, for a primary recipient, where they are
placed: not measured at a large installation's size.

### The rows

| Concept | Owned by | What it is |
|---|---|---|
| `v1:library:share` | the **sharer** | The grant: `recipientUserId` **or** `recipientGroupId` with `memberUserIds`, `recipientDisplayName` (the person's or group's name, a snapshot), `artifactId`, `title` (the file's name, a snapshot; absent on shares made before Nov 20 2026), `days`, `expiresAt`, `revokedAt`. |
| `v1:library:shareNotice` | the **recipient** | A display row: `shareId`, `artifactId`, `sharerUserId`, `sharerDisplayName`, `title`, `mimeType`, `format`, `size`, `expiresAt`, `endedAt`. |

The grant is the **sharer's** because a grant the recipient owned is one the
recipient could extend. The notice is the **recipient's** only so their own
stream hears it arrive: row admission gates graph events by owner, so a
sharer-owned row could never reach the recipient's *Shared with me* list live.
**The notice grants nothing.** Every access reads the share it names.

Both concepts are `@serverWritten`. Their four writes (`putLibraryShare`,
`endLibraryShare`, `putLibraryShareNotice`, `endLibraryShareNotice`) are
`@serverOnly` and reached only through `integrations/library/sharestore`, after
`integrations/library/share.go` has decided the act under the original caller.
A raw insert by the sharer is refused too: it would skip the four lifetimes,
the directory and the ownership check.

### The calls

| Call | Who | Answers |
|---|---|---|
| `libraryShareDirectory(groupId?)` | holder of `execute app:files/share` | rows `{userId, displayName}`, then `{groupId, displayName, members}`; with `groupId`, the people that group's share would reach |
| `libraryShareFile(artifactId, recipientUserId \| recipientGroupId, days \| until)` | holder of the part, a signed-in person, on their own non-archived file | `{shareId, expiresAt, days}` |
| `libraryShareStop(shareId)` | the sharer, or someone overseeing the share (below) | `{shareId, stopped}` |
| `librarySharesOverseen()` | any signed-in person | every ACTIVE share they may see and stop, their own included, with `ownerDisplayName` and `mine` |
| `librarySaveSharedCopy(artifactId)` | the recipient, while the share is active | `{artifactId, fileId}` of the new copy |
| `librarySharesForArtifact(artifactId)` | the sharer | the file's ACTIVE shares (`id` is the shareId) |
| `librarySharing()` | the sharer | every ACTIVE share of theirs, across all their files: the Files app's *Sharing* page |
| `librarySharedWithMe(artifactId?)` | the recipient | their notices that have not ended or expired |

**Renew.** Calling `libraryShareFile` again for a person (or group) whose share
of the file is still active updates that same share: the new `expiresAt` and
`days`, and the notices' `expiresAt` with it. After a stop
or an expiry it makes a **fresh** share at a new id; the ended one stays,
stopped, as the record. A share is never reused once ended, because every write
is a read-merge and an ended share's `revokedAt` would ride along. The check
and the write run under the file's version gate, so two clicks on two replicas
cannot make two active shares.

**Refused:** a file that is not the caller's (a cluster owner included), an
archived file, anything but a `kind=file` artifact, the caller themselves,
anyone or any group the directory does not offer (one sentence for "does not
exist" and "not yours to pick"), a group with nobody in it but the caller, both
or neither of a person and a group, both or neither of `days` and `until`, any
other number of days, an end date that has passed or is more than 90 days
away, and a borrowed or synthetic actor --
a deployable visitor's call under the site owner's authority, or an automation,
is not a person deciding to share.

### Every access re-checks the share

`GET /artifacts/{id}/content` falls back to the shared path when the caller's
own read finds nothing (with `?pipelineRun=` the fallback is instead the pipeline-run
path, `PipelineRunFile`: a developer reading a run's pipeline log, not the share
lookup), and `librarySaveSharedCopy` uses the same resolver,
`EngineLibraryStore.SharedFile` (`component/server/artifact_handler.go`):

1. The caller's own notice for the artifact names the share and the sharer.
2. The share is read **under the sharer's borrowed authority** -- never
   internal origin -- with `memql.ContextWithFreshRead`, from an `@cache(0)`
   query. It must reach the caller (name them, or, for a group share, list them
   in `memberUserIds` while they are still an active member of the group), name
   the artifact, carry no `revokedAt`, and
   expire after now **on this node's clock** (compared in Go: the result
   cache's key carries no clock).
3. The artifact and its file are read under the sharer: still theirs, a file,
   not archived.
4. The blob key is held to the **sharer's** `library/{owner}/` prefix
   (`core/librarykey`) before a byte is read.
5. The caller must be somebody the client boundary lets read the file, asked of
   the two rows as the engine records them
   ([above](#a-clients-file-stops-at-the-client-boundary);
   `TestSharedFileRowsAskTheBoundaryAboutTheRowsAsTheEngineRecordsThem`,
   `TestTheDownloadRoutesEngineAdapterAsksTheEnginesClientBoundary`).

Any failure is the route's ordinary `404`. A shared read serves the current
version only: `?version=` is a `404` too.

**The copy** is a new `v1:library:file` (`source: derived`) in the recipient's
own `library/{owner}/` prefix, written through `component/server/libraryfile`
under the recipient's actor and counted against their storage, then promoted to
their index at once. It is theirs: it stays after the share ends and the sharer
cannot see it. It is read like an upload: a readable copy goes through the
`libraryAnalyzeFile` pass (summary, chunks, embeddings) after the answer goes
out, so `librarySimilarArtifacts` and training find it; an opaque one (`format:
other`) is ready at once with `embeddingStatus: none`. Saving again makes
another copy, by design.

### Ending a share

- **Stop**: `libraryShareStop` reads the share back as the caller's own (the
  end runs at internal origin, which skips the write guard's owner check), sets
  `revokedAt`, and sets the notice's `endedAt`. The next access on any replica
  is refused.
- **Stop by someone overseeing it** (Nov 20 2026, item 13 of the Nov 19 call):
  a share that is not the caller's is stopped only when
  `librarySharesOverseen()` -- asked fresh, the same list the Files app's
  Sharing page shows under "Shared by" -- names it; the share is then read back
  and ended **under its sharer**, as the archive cascade does. Anything else
  is refused with one sentence whether or not it exists. The rule
  (`component/memql/library_share_oversight.go`), by the cluster's role ladder:

  | Caller | Sees and may stop |
  |---|---|
  | owner (there can be several) | their own and everyone else's, **other owners' included** |
  | developer | their own, and those of anyone ranked below them: admins', members', viewers' -- **not other developers'** |
  | admin | their own, and members' and viewers' -- not owners', developers' or **other admins'** |
  | member | their own, and viewers' |
  | viewer | only their own |

  In short: everybody oversees the people ranked strictly below them
  ("trickle-down of authority"), nobody an equal -- except owners, who see
  each other's. José decided it on the Nov 20 2026 call: "owners can see
  everybody including each other's", "developers cannot see each other's
  stuff", and "this is just overall, a permissions hierarchy thing". It
  replaced a Nov 20 draft in which owners did not see each other and
  developers did. Everybody is shown only the shares they can stop. A custom
  role slots in by its rank; one ranked exactly where the catalog ranks
  `owner` counts as an owner. A sharer whose role does not resolve ranks at
  the ladder's floor, below everyone. A borrowed, synthetic or client-account
  caller oversees nobody. The sharer's rank is read off their user row
  (`role`), as the row-authz rank tier reads it. **By account, through the
  client boundary:** the ranks are the cluster's, so the rank rule alone would
  show an owner every account's shares. A person on the primary side is
  listed, and may stop, a share recorded under a client account only once
  that account admitted them; their own shares stay theirs wherever they are
  recorded, and an untitled share of a client's file reads as "Untitled file"
  to them. Anyone else (a person below admin rank or in an account's own
  role, the operator credential) is listed what the rank rule lists them.
  Tested in `TestFileSharingBetweenRanksDB`
  (`OversightFollowsRank`, `OversightStopsAtTheClientBoundary`).
- **Expiry** writes nothing: every access compares `expiresAt`, and both lists
  filter it out.
- **Archive**: every access refuses an archived artifact as soon as it is
  archived. The `endSharesOnArtifactArchive` automation then ends the file's
  shares and notices so it leaves every list; its builtin
  (`libraryEndSharesForArtifact`) admits that engine automation and nothing
  else, and acts only on an artifact it reads back, under its owner, as
  archived. A run that never fires leaves a stale list entry, never an open
  door.

Both concepts broadcast `graph.node.created` and `graph.node.updated` across
the mesh (`component/node/routing.go`), which is what makes a share arrive, and
a stop leave, live on a replica other than the one that took the write.

---

## Search by meaning

After an upload, a detached analysis pass runs: extract text for the known
types, write a summary, chunk at roughly 1800 characters with 180 of overlap,
and embed each chunk into `v1:library:fileChunk`. The file moves
`stored` -> `analyzing` -> `ready`, or `failed` **with the reason on the row**
-- never a silent partial. `embeddingStatus` (`none` / `partial` / `complete`)
is how a caller tells "not similar" from "not indexed yet".

`librarySimilarArtifacts(text | artifactId, limit)` runs the similarity read
over those chunks under the caller's own actor and folds the hits to artifacts
by best score.

> **WARNING: the candidate pool is an approximation.** The underlying
> `similarTo` applies no per-row authorization and cannot be told whose rows to
> consider, so the pool is widened (20x the limit, bounded 100-500) and then
> filtered to the caller. A caller whose best hit falls below the pool cut-off
> still misses it. Making this exact needs an owner-aware vector read in
> `integrations/similarity`.

Chunks are `v1:library:fileChunk` and deliberately **not**
`v1:knowledge:documentChunk`: that concept requires a knowledge domain, and
the domain concept is not declared in the engine tree.

---

## Train into a domain

**Uploading a file does not train it.** A file is yours the moment it lands;
putting it into a knowledge domain is a separate, recorded decision, and
nothing is trained by default.

`libraryTrainFile(fileId, domainId)` ingests the file's text into the named
domain with `sourceRef: artifact:<artifactId>`, appends the domain to the
file's `trainedIntoDomainIds`, and audits it.

> **WARNING: the domain-write check is a seam, and it is deny-by-default.**
> `knowledgeDomain` is declared in no `.memql` file in this tree, so the engine
> cannot read the row or lean on a row-authz tier to decide who may write to
> it. `libraryTrainFile` therefore delegates to a
> `library.DomainWriteAuthorizer`, allows a cluster owner unconditionally, and
> **refuses everyone else when nothing is wired**. Nothing in this repository
> wires it, so on the engine alone only an operator can train. A product that
> owns the knowledge concepts must supply the authorizer.
> Permissive was rejected deliberately: `integration.knowledge.ingest`
> performs no authorization of its own.

Training reconstructs the text from the stored chunks (overlap-aware) rather
than re-extracting from the blob, because the plug-in context exposes no blob
download. The bias is one-directional -- a missed seam repeats a little text,
never deletes any.

---

## Archive

`archiveArtifact(artifactId)` is the first write that removes something from
the Library. It is a **soft** delete: the engine is append-only by
`(id, createdAt)`, so an archive is a re-version carrying `archived: true`.
History, labels and `sourceConceptRef` all survive. When the artifact is
file-backed, the backing `v1:library:file` is archived with it.

`libraryArtifacts()` excludes archived rows; the Bin app is where they live.

> **INFO: the list filter is spelled `row.archived != true`, not
> `row.archived == false`, and the difference is load-bearing.** Measured against
> Postgres, `!= true` keeps rows whose payload has no `archived` key at all --
> every artifact promoted before the field existed. The equality spelling would
> drop them, emptying every existing Library on deploy.
>
> The Bin's own read spells it the other way -- `libraryArchivedArtifacts`
> filters `row.archived == true` -- and that asymmetry is correct rather than an
> oversight. "Not archived" has to be null-safe because a row with no key is
> not archived; "IS archived" is a positive test, and the same row genuinely
> fails it. The two are inverses in meaning and not in spelling.

### Restore (memql#4784)

`restoreArtifact`, `restoreLibraryFile` and `restoreLibraryFolder` take things
back out. Nothing was destroyed, so nothing is reconstructed: each is a
re-version carrying `archived: false`, and the row arrives with its labels, its
folder, its provenance and every earlier version exactly where they were.

**The pair is CLIENT-DRIVEN, and that is not a shortcut.** Archiving an
artifact archives its backing file through `archiveFileOnArtifactArchive`; the
mirror of that automation cannot exist, because it would ride `node.updated`
filtered on `row.archived == false` -- essentially every artifact update -- and
together with the archive automation the two close a cycle where each write
publishes an event the other subscribes to. So the Bin calls both mutations,
index first, exactly as the recursive archive walk calls its own writes.
Re-running an interrupted restore is idempotent: whatever landed is simply
absent from the next plan.

**A folder comes back EMPTY.** Everything that was inside it is its own row and
its own decision, which is what lets somebody take one file back without
undoing everything they filed away.

**A folder that was DELETED rather than archived does not come back at all**,
and cannot be asked to: it held no file anywhere beneath it, no folder read
returns it, and `restoreLibraryFolder` clears `archived` alone. See
[An empty folder is DELETED, not archived](#folders).

**Nothing expires.** There is no retention sweep, no quota-driven cleanup and
no expiry anywhere in the product: archived items accumulate and are kept until
somebody acts. Archived file bytes DO count against the user quota (see
`StorageFootprint`), which is the one place the accumulation is visible.

---

## Origin link states (epic memql#4783)

A file pushed from a fleet machine carries `uploadedFromWorkerId` and
`uploadedFromPath`, and those two together are the key a re-push resolves on:
uploading the same path from the same machine again versions the SAME logical
file rather than adding a row. Both upload routes do it -- and the chunked one
matters more, because a watched folder of client video is entirely above the
one-shot threshold.

`linkState` records how the copy stands against that machine:

| State | Means |
|---|---|
| absent | No origin link. A browser upload has none to have. |
| `synced` | Matched the origin when it was last checked. |
| `stale` | The machine has newer bytes that have not arrived. |
| `origin_gone` | Not at that path any more, or the machine is unreachable. |

**Absent is not a fourth state.** "We do not track this file" and "we track it
and it is fine" are different answers, and a reader that collapsed them would
badge the whole Library as in sync.

**The engine writes exactly one of them.** An upload naming a `(machine, path)`
is stamped `synced` -- at the instant those exact bytes arrived the copy did
equal the origin, which is the strongest evidence there is. The other two are
answers only something looking at the origin can give, so the cockpit's verify
lane reports them through `setLibraryFileLinkState`; `linkCheckedAt` says when.

**It only ever FLAGS.** A deletion or a disconnection at the origin sets
`origin_gone` and never archives, moves or deletes the copy. That is the whole
point of a backup, and it is why this is deliberately not a data-origins mirror
(memql#4378): a mirror reconciles deletions, a backup retains and flags.

**A re-push after archiving starts a fresh file.** The key read excludes
archived rows, so new bytes never land in a row nobody can see -- which would
show the person nothing arriving while the backup reported success.

---

## Watched folders (memql#4841)

The arrangement those states come from: one folder on one of the owner's fleet
machines, kept arriving in a Library folder. `v1:library:watchedFolder`, set up
in MemQL OS at **Files -> Backups**, swept by the cockpit on that machine.

**The arrangement lives in the graph; the path is the machine's to refuse.**
A person sets a backup up from a browser -- possibly on a different computer,
while the watching machine is asleep -- so the row has to survive that machine
being off and a re-install. But its path is then one the CLUSTER is naming on
somebody else's disk, which is the situation the cockpit's `CheckWorkspace`
already exists for. The cockpit checks every path against its own
`policy.yaml` `backup.roots` (default-deny) before reading anything, and
answers `originState=refused_by_policy` when it will not.

That refusal is a state of its own rather than a flavour of `unreadable`, and
the distinction is the repair: nothing about the folder is wrong, and no amount
of looking at the Library fixes it -- somebody has to add the path on that
machine. Collapsing the two would send a person hunting a permissions problem
that does not exist.

**`lastSweepAt` is server-stamped.** `reportLibraryWatchedFolderSweep` writes
`now` and does not accept a time from the caller, for the reason
`linkCheckedAt` does not: a machine that could name its own check time could
claim to have looked when it did not, and the field's entire value is that it
makes a stale `ok` honest.

**Absent is not `ok`.** A watch no cockpit has reported on yet has no
`originState` member at all, and that is a third answer -- "waiting for that
machine to check in" -- which must not read as "the folder is fine". Same
discipline as `linkState` one level up.

**Nothing here is `@serverOnly`, and nothing needs to be.** No field is a
credential; the arrangement names a machine and a folder the caller already
owns, and the gate that matters runs at the upload, where `verifyProvenance`
resolves the claimed machine in the caller's own fleet and refuses anything
else. A watch naming a machine somebody does not own is read by no cockpit and
pushes nothing.

**Archiving a watch removes nothing.** The files that arrived through it are
ordinary Library files owned by the same person, and the one-way invariant does
not stop applying because the arrangement ended. Nothing reaches the origin
either: stopping a backup does not delete anything on the machine.

Operator-side documentation in the monorepo:
[Cockpit watched folders](https://github.com/znasllc-io/memql/blob/main/cockpit/docs/watched-folders.md).

---

## Agent tools

Both run as the person the agent is acting for, never with wider reach.

| Tool | What it does |
|---|---|
| `artifactSearch` | Looks through that person's own Library by meaning. Takes `text` or `artifactId`, plus a `limit` (default 5). |
| `artifactTrain` | Trains one of their files into a knowledge domain. Takes the `fileId` (not the artifact id) and a `domainId`. Refused when the file is not theirs, when it has no readable text, or when they may not write to that domain. |

`artifactTrain` is for when the person asks. Uploading is not training, and an
agent should say which file and which domain it is about to use before calling
it.

---

## Promotion, and one thing to know before changing it

A file becomes an index row through the `indexFileOnCreate` automation, which
carries `@filter(row => row.status == "stored")`.

**That filter is load-bearing.** `graph.node.created` fires on every write, not
only the first, so without it every `setLibraryFileStatus` would re-promote the
file -- and because `createArtifact`'s body is a bare `insert{}` that drops
unnamed fields, each re-promotion would wipe the artifact's labels. It is also
why `createLibraryFile` stamps `status` itself rather than accepting it as an
argument.

For the same reason, the analysis pass **re-stamps** the index row itself when
it finishes, carrying `labels` and `archived` forward. Anything else that
updates an artifact must do the same.

The index's `source` enum is the **union** of every backing concept's own
`source` enum, and has to be: the promotions pass the backing value straight
through, so a value a backing row can hold and the index cannot is a promotion
that refuses at execute time -- the row keeps its bytes, gets no index row, and
never appears in the Library.
`TestEveryBackingSourceValueIsPromotable` pins the containment.

**A record of Work belongs to MemQL OS.** The Library is the person's and is
the same from every Work destination
([Work in a deployable](deployables.md#work-in-a-deployable)), and a record
copies its source's title. So `indexCalendarEventOnCreate` fires for a MemQL OS
event only, the engine refuses a record whose source is a deployable's Work
row whoever asks for one, and a session signed in to a deployable neither
reads nor changes a record whose source is a Work row. A deployable's calendar
events therefore have no Library record. What decides is the `sourceConceptRef`
a record names, never its `kind`
(`TestADeployablesSessionDoesNotReadTheLibrarysRecordOfMemQLOSWork`,
`TestTheLibraryKeepsNoRecordOfADeployablesWork`).

---

## Related

- [Deployables](deployables.md) -- publishing a zip artifact as a hosted site.
- [Front door](front-door.md) -- how a site hostname gets a certificate.
- Sub-project J (commerce memory: orders, line items and inventory mirroring by
  webhook with Admin-API reconciliation) has its own record. Nothing about
  orders or inventory is stored by the Library or by a storefront deployable.

## Images requested through document feedback

Markdown review can research new images, generate illustrations with a local
image model, or mix both when requested. Vision models describe images; they do
not necessarily generate them. Image generation requires a fleet runtime that
advertises `image_gen`; the document workflow uses the local-only routing policy
and does not fall back to a paid image service.

The DSL selects sources and generation prompts, acquires each image separately,
and proposes ordinary Markdown image links to the saved Library artifacts.
Imported images retain their source page, direct URL, attribution and stated
reuse license. Generated illustrations retain their prompt, actual served model
and run/step provenance, and their proposed captions identify them as generated.
Source evidence is assessed by the research workflow; a saved license statement
is not an independent legal determination.

Images are limited to PNG, JPEG, GIF and WebP, eight MiB and 24 million pixels
per asset, with at most 64 prepared assets per revision. Acquired images are
saved before proposing document edits. The proposal pins their versions and
byte hashes and rechecks them at approval and application. A source that cannot
be retrieved or a model that is unavailable remains an explicit incomplete
operation, not a successful image. Saving an image does not approve its insertion
into the document. Human-supplied attachments keep their existing separate limits.
