---
title: Productivity tools and organization marketing workflows
audience: internal
status: draft
area: planning
sinceVersion: 0.23.8
owner: znas
---

# Productivity tools and organization marketing workflows

**Status (2026-12-08):** Most of this plan shipped. MemQL Productivity Tools
0.2.0 runs in desktop VS Code and VS Code for the Web on macOS and Linux. It
uses the MemQL extension's connection and keeps no credentials of its own. It
edits Markdown, email templates and PDFs offline, saves connected files as new
revisions, and refuses a concurrent save made through another replica.
Markdown has revision-bound comments and approved revision jobs. Files open in
the browser editor by default, ZIP archives download intact, and Campaigns
hands template content to the editor. Storefront signups, recurring series and
per-organization isolation shipped in Campaigns. Still open: comment replies
and threaded resolution, and feedback-driven revision of PDFs and email
templates.

The shipped behavior is described in
[MemQL Productivity Tools](../../../editors/productivity/README.md),
[the editor architecture](../../../editors/README.md) and
[campaign sending](../../public/operate/campaign-sending.md).

## Comment replies and threaded resolution

A comment is a single record today. It has no replies and no resolved state,
as the Productivity Tools README says.

- Store replies and resolution in MemQL, with the comment they belong to.
  Check them on the server. Hiding a control is not authorization.
- Keep the anchor rules. A thread stays on its saved revision and quote. A
  later revision shows it as outdated instead of moving it.
- A reply or a resolution is discussion. It never starts work.
- Test that a reply and a resolution written through one replica appear in an
  editor session on another. Comments already have this test
  (`integrations/library/review_replica_test.go`).

## Feedback-driven revision of PDFs and email templates

Markdown has the whole loop. A person selects comments, MemQL prepares a
proposal, a person approves it, and the fixed `reviseLibraryDocument` template
writes a separate draft (`dsl/library/automations.memql`). PDFs and email
templates can be edited, previewed and published, but they take no comments
and run no revision jobs.

- Let a person comment on both formats. A PDF comment anchors to a page and a
  place on it. A template comment anchors to the template revision and the
  selected part.
- Apply the Markdown approval rules. A person approves one proposal against
  one revision before a job starts. A changed proposal or revision invalidates
  the approval, and the server checks it. Repeated approval requests start one
  job.
- Use the existing Materializer, work and approval records. The extension
  calls no model vendor and runs no work itself.
- A template revision produces a candidate. It never changes the approved
  Campaigns template or a send that has started. Publishing stays a separate,
  revision-checked action.
- Do not claim PDF text reflow or destructive redaction unless both are built
  and tested.

## Acceptance checks still open

The other checks in this plan pass. Two remain, both for the work above:

- Comments on PDFs and email templates persist in MemQL and appear in another
  editor session.
- Applying a suggestion to a PDF or an email template requires human approval
  of unchanged content and records a single durable work run. The Markdown
  version is tested in `integrations/library/revision_db_test.go`.
