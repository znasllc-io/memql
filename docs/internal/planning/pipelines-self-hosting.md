---
title: MemQL self-hosted delivery implementation
audience: internal
status: draft
area: planning
sinceVersion: 0.24.0
owner: znas
---

# MemQL self-hosted delivery

**Status (2026-12-08):** MemQL pipelines replaced GitHub Actions, which were
retired from 2026-10-17 to 2026-10-19. Release candidates, Cluster > Updates
and SARIF upload also shipped. Three gaps and five delivery items remain,
below. The open items of the October 4 delivery plan are folded in here.

[Pipelines](../../public/operate/pipelines.md) and
[release candidates](../../public/operate/release-candidates.md) describe what
shipped. Installation revision effects have their own plan:
[installation revision effects](installation-revision-effects.md).

## Gaps

- **Fence the automation executor's writes.** Recovery observes automation
  claims (`component/automations/claim_observation.go`), but the executor's
  journal writes are not fenced. A replica that lost its claim can keep
  writing the run. Install a write guard, as the pipeline driver does with
  `workjournal.WithWriteGuard` in `component/pipelinerun/lease.go`.
- **Pin indirect DSL callees in the recovery fingerprint.**
  `Automation.DefinitionFingerprint` (`component/automations/types.go`) hashes
  only the automation's own definition. A changed logic, query or mutation
  that it calls leaves the fingerprint unchanged, so a run can resume against
  changed callees. Add the engine and bundle versions, or the callees' own
  definitions, to the fingerprint.
- **Decide Code Quality parity.** The native CodeQL scan already runs the
  deterministic Code Quality suites beside `security-extended`
  (`scripts/ci/codeql-scan.py`). Nothing native replaces GitHub Code Quality's
  AI findings and autofixes. Decide whether to keep that GitHub product for
  them (it uses Actions and draws license and AI-credit charges) or to accept
  the gap. Record the choice in the
  [CI decision record](../ops/ci-design.md).

## Delivery items

These come from the October 4 delivery plan and were checked against main on
2026-12-08.

- **Document rollout verification and false greens.**
  `docs/public/operate/pipelines.md` covers neither `memql-verify` nor false
  greens. Its `verify-rollout` steps are only manifest examples. The milestone
  checklist the plan called for, `docs/internal/ops/pipelines-milestones.md`,
  was never written. (Plan task 8.)
- **Add the docs, deploy and notify stages.** `memql-package.yaml` has none of
  them. `cmd/memql-verify` is not built into `deploy/toolchain-image`, and
  nothing runs it outside test fixtures. Build it into the image, then add a
  release deploy stage that runs it against the installation and a notify
  stage that names a channel. (Plan tasks 10 and 11.)
- **Expose the false-green count.** `pipelines.CountFalseGreens`
  (`component/pipelines/falsegreen.go`) has no caller outside its own package.
  Add an owner-scoped builtin that returns it, and show the count on the
  pipeline page. That page also does not say whether each notify stage's
  channel is ready. (Plan tasks 12 and 14.)
- **Show delivery on the run page.** A delivered notify step records its
  channel, kind, status and send time (`deliveredReceipt` in
  `component/pipelinerun/notify.go`). The OS step row reads none of these
  fields (`clients/os/src/apps/deployables/pipelines/rows.ts`), so the run page
  does not say where a notification went. The copy for the notify refusal
  codes already exists. (Plan task 15.)
- **Open a Library file from a notification link.** Notification links point
  at `/?libraryFile=<id>` (`notifyFiles` in `component/pipelinerun/notify.go`),
  but `clients/os` never reads that parameter, so the link does not open the
  file. (Plan task 16.)
