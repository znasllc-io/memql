---
title: Cutting a release
audience: public
status: stable
area: operate
sinceVersion: 0.20.0
owner: znas
---

# Cutting a release

A release starts from a verified commit, builds its artifacts, and publishes an
approved candidate to the release catalog. Installing that release is a separate
operator decision. Advancing `main` does not update an installation's selected
release.

In **Pipelines → Releases**, **Cut release** is available when the installation
has a build-enabled release profile. The profile supplies the source, version
file, permitted destinations and installed DSL recipes. Existing assembly plans
remain available for artifacts that have already been built; see
[Assembling release candidates](release-candidates.md).

```mermaid
flowchart LR
  Source[Newest tested main commit] --> Version[Read source version]
  Version --> Tag[Confirm immutable tag]
  Tag --> Build[Full native release build]
  Build --> Candidate[Prepare candidate]
  Candidate --> Approval[Owner reviews and approves]
  Approval --> Publish[Publish approved artifacts]
  Publish --> Catalog[Verify signed catalog]
  Catalog --> Select[Separate installation selection]
```

## Prepare and start

1. Choose the configured release profile and its repository pipeline. Selecting
   a pipeline does not prove access; **Check source** verifies the current owner,
   connected source, repository identity, default branch and required checks.
   It also chooses the commit: the newest one on the default branch whose
   required checks passed ([Which commit a release takes](#which-commit-a-release-takes)).
2. Review the saved commit, version and immutable tag. The version comes from
   the profile's declared file at that exact commit, such as `VERSION` or a
   component's package file. An installed product recipe chooses the tag using
   the declared prefix. The browser cannot choose a different repository,
   credential, recipe or destination.
3. Start the saved release. The native scope confirms or creates only the tag,
   then opens the full native release run for the selected commit. It does not
   publish a GitHub Release before its file artifacts exist.
4. Follow the saved request in Releases. The request survives a reload or a
   different serving replica; it links to its exact pipeline run when known.

Source verification requires every configured required check to succeed under
its declared GitHub App identity. If a merge commit has no required check
result, the native reader may use its uniquely associated merged pull request
only when that PR's head is the merge's second parent and has the identical Git
tree. The record identifies where the checks ran. Pending, failed, partial or
ambiguous results do not use this fallback.

The saved commit must remain included in the configured default branch. A later
unrelated commit on `main` does not retarget the selected release. Changed source
identity, revoked access or an altered profile stops new effects.

### Which commit a release takes

**Check source** looks back along the default branch's first-parent history from
its newest commit, at most 20 commits, and takes the newest one whose required
checks all completed successfully under their declared GitHub App. It then proves
that commit exactly as above. On `memql` the required check is
`MemQL / memql / push`, which only a push to `main` reports, so a release comes
from a commit whose full push run passed. The commits of a merged branch are not
on the first-parent chain and are never taken.

Each newer commit is passed over, and the saved release records why:

| State | Shown as | Meaning |
| --- | --- | --- |
| `pending` | Checks running | A required check has not finished. |
| `failed` | Checks failed | A required check completed without success, for any reason but cancellation. |
| `cancelled` | Superseded | A required check was cancelled, which is how a run that a newer push superseded ends. |
| `missing` | Not tested | No required check reported: a commit inside a multi-commit push, or one whose run never opened. |

So `main` does not have to sit still while a run goes: pushing during the two to
three hours a full run takes leaves the last commit that passed ready to release.
The release's **Source** step shows the commit it took, the newest commit on the
branch when the source was checked, and each newer commit with its state.

A merge commit that no required check reported on is not passed over. It is
offered to the proof, whose merged pull request fallback alone can judge it; if
the proof refuses it, **Check source** reports that refusal rather than looking
further back. Checking again looks back afresh.

Evidence the look back cannot read stops it, and nothing is saved: a truncated
check listing, a check not bound to its commit and App, the required check name
reported by another App, or two latest runs for one check. It never passes over
such a commit to reach an older one.

When none of the commits it looked at passed, **Check source** is refused with
`release_source_untested` and counts what it found, for example "2 running,
1 failed, 17 untested". Nothing is saved, so there is no request to look for:
check the source again once a commit's checks pass.

### Prepare and land the version change

If the version's tag already names another commit, the request explains that a
version change is needed. Open the repository's change-request form, select
**Prepare a proposal**, and scope the request to the version file and required
version stamps. Review the resulting change before landing it. When GitHub
reports pull requests disabled, **Land change** separately confirms the exact
commit using the connected repository owner's GitHub grant. Otherwise use the
repository's pull-request review path. Landing rechecks the credential's owner
and current repository permissions; a different or missing owner is refused.
Wait for the default-branch checks to
pass before preparing the new release. The release
flow never writes directly to `main`, increments a version silently or moves an
existing tag.

Approval authorizes the requested scope; it does not mean proposal preparation
finished. A stopped draft or independent review appears in the request panel with
its recorded reason. **Revise request** restores the statement and allowed paths
to the form, preserving the old attempt. Submitting that form creates a new
request; opening or refreshing the saved result never retries the failed work.

The current native run identity includes repository, commit, mode and event; it
does not distinguish two release tags on the same commit. Therefore two
component releases that require separate full release runs need separate
verified commits. For example, release the engine changes first, then land a
Cockpit-only version preparation before starting its release. A conflicting tag
on an already released commit is refused rather than silently reusing a
mismatched run.

## Build, review and publish

The native pipeline reads the selected commit's manifest and retains build
artifacts and verified receipts in the Library. The saved release observes that
exact full run. Observation never starts another run or prepares a candidate.
Once the build succeeds, **Prepare candidate** executes the captured product
recipe to assemble its exact artifacts and publication destinations.

A release run skips an artifact-free check when the run that tested the same
source already passed it ([What a release reuses](#what-a-release-reuses)).

Review and approve the candidate separately. Approval binds its source,
artifacts and destinations; a successful build is not approval. **Publish
release** then runs the profile's captured publication recipe under that exact
approval. A product may compose the existing native draft creation, artifact
publication, promotion and catalog-sealing operations. The recipe cannot approve
its own candidate, switch candidates or install a release.

For GitHub file assets, create the draft before uploading, verify all required
uploads, and promote it only afterward. A registry publication verifies the
selected immutable digest. The signed catalog entry records completed native
publication evidence; a build result alone is not a published release.

The UI reads verified catalog state separately from build progress. An
unavailable catalog is not reported as empty or successfully sealed. Installation
selection remains in the installation workflow after publication.

## What a release reuses

A release repeats little of what already passed on its source. It compares git
tree hashes, not commit ids: the merge commit of an up-to-date pull request has
the pull request head's tree, and a merge-group run tested exactly the tree that
landed. The driver reads each run's tree from GitHub before it reads the plan,
and when that read fails the run neither offers nor takes reuse, so the release
runs every step.

The release skips a step, as `pipeline_passed_earlier`, only when all of this
holds. Anything else runs the step.

- The step declares `verification: true`: a digest-pinned cluster container with
  no secrets, repository token or artifacts, and no run identity in its
  environment ([Reusing verification evidence](pipelines.md#reusing-verification-evidence)).
- Another successful run of the same pipeline, owner and repository executed it
  on the same tree, and finished within the last 24 hours. A scheduled scan does
  not count, nor does a run that was asked to stop.
- The two steps have one definition: the engine revision, workflow, command,
  image, services, shard and packages all match. The run's event, mode, version
  and commit, and which stages come first in the plan, do not take part.
- The source executed the step itself and reported no artifact. A pass that source
  only carried from an earlier attempt, reused from another run, or carried forward
  from an earlier push does not count.
- The installed `evidenceReuse` policy admits the source, and that source ran under
  the same policy version. The engine's default admits nothing.

**These always run in the release:**

| Steps | Why |
|---|---|
| `images`, `client-images` (Contour), `cockpit-release`, `release-files`, `build-tools` | Every artifact a candidate pins comes from the run it names |
| Anything that declares artifacts or an image build, such as `os-checks`, `proving` and the editor lanes | The same rule. A report is an artifact |
| `go-vulnerabilities`, `npm-vulnerabilities`, `sbom` | As above, and a scan is not a function of the tree: advisories change daily, and a release records findings where a pull request fails on them. The release keeps a report from its own day |
| `go-checks`, `fuzz`, `utcp-conformance` | They do not declare verification. `go-checks` compares against the event's base |
| `docker-integration`, `computeruse` | Native fleet steps, outside the verification contract |

**A sharded step is reused whole.** Shard slices follow the timing table, which
every successful full run moves, so a release takes the source's split when the
source's shards hold exactly the packages the plan selected. Either every shard
is covered or none is.

A pull request usually runs `affected`, so it covers fewer packages than a full
release, and its `go-tests` and `db-tests` qualify only when its selection went
full. The release commit's `push` run covers them, and **Check source** takes a
commit only once its required checks have passed, so that run has finished.

**A push may carry a step forward** from an earlier push whose change left it
untouched ([pipelines.md](pipelines.md#carrying-a-verified-step-forward-on-the-default-branch)).
Such a step was not executed on the release's tree, so the release executes it, with
every shard of it, and reuses only what the push executed. A release never stands on
a carried step: candidate coverage refuses one named as evidence, so the 24-hour
bound holds for every check a release ships with.

A reused step has no log of its own in the release. Its log stays on the run it came
from, under that run's artifact retention, which is usually shorter than a release's.

**A candidate says where each receipt came from.** Assembly records
`reusedFrom` on the evidence, and coverage proves it against the journal on every
read ([release candidates](release-candidates.md#reused-steps)).

**If a candidate is refused over a reuse.** Preparation names the step and the
reason. A successful run is never replaced, so re-running it cannot help: turn
reuse off for releases in the installed policy and cut the next version.

Reuse needs an engine and sources from this release on: a run opened by an earlier
engine has no tree hash. A release the engine upgrade separates from its source
executes everything, because the engine revision is part of the definition.

## Recover an interrupted request

Open the existing saved request before starting another. An unknown response
retains the original operation intent. **Check interrupted release** observes the
same tag and run; it never issues a replacement tag or build request merely
because an observation found nothing. Unconfirmed effects remain visible as
unconfirmed, not as a successful cancellation or cleanup.

Each request captures its installed recipes and source/authority configuration.
A replica resumes that captured selection and checks current authority before
every new effect. A configuration change cannot reset the same release's
once-only fences. Existing history remains readable, but changed or revoked
authority may require operator attention.

**Publish release** finishes the whole release in one call, and it keeps going if
the page closes. Publication recovery uses the candidate's native draft, upload,
promotion and catalog journals. If a publication stops, press **Publish release**
again: the configured recipe resumes verified prior work rather than publishing
another draft, and an upload cut off part way is replaced. Do not delete an intent,
move a tag, fabricate a receipt or replace an approved destination to make recovery
appear successful. See
[Publish a whole release in one call](release-candidates.md#publish-a-whole-release-in-one-call).

### Recover a failed build

A failed build keeps its saved release. When the cause is in the code, fix it
and release a new version. When it is environmental (a machine, a network, a
provider), open the run the release names and choose **Re-run failed**. On a
disconnected pipeline the run page hides that control; call
`builtin pipelinesRerun(runId: "<run id>", failedOnly: true)` instead. The
re-run is the next attempt of the same release, at the same commit and tag. It
runs again every step that failed, was blocked or was cancelled, and every step
that produces artifacts (one that declares `artifacts` or an image build, or
whose earlier receipt named any), so each image and file the candidate pins
comes from the attempt the candidate names. Every other passed step is carried
as `pipeline_passed_earlier`, and that includes what the attempt
[reused](#what-a-release-reuses). A step that failed runs again rather than being
reused, and so does a whole re-run's every step: a re-run is someone asking for
the checks to run.

The saved release adopts the re-run the next time it is read. The newer
attempt must name the recorded one in its `rerunOf` chain, the recorded
attempt must have finished without success, and no candidate may exist yet.
Anything else keeps the recorded run, and the release reads as an unconfirmed
operation until the attempt it names is the one re-run: re-run that attempt,
not an older one or another check run's. Candidate preparation then proves
each carried step against the attempt that executed it: the same release, the
same step definition and packages, and an artifact-free success. It records
the proof as `carriedFrom`. A step the attempt reused is proven against the run
it came from, and its source goes in the manifest as `reusedFrom`. An unproven
carry refuses the candidate, naming the step.

A release whose first attempt was opened more than 24 hours before the re-run
carries nothing: every step runs again, so vulnerability scans and the rest are
current. If a provider outcome cannot be established, keep that uncertainty and
its original fence intact.

## Configure the native flow

`MEMQL_RELEASE_PROFILES` is opt-in operator configuration. A build-enabled
profile currently declares one component and one release-run alias. In addition
to its existing version source and fixed publication authority it declares:

| Field | Meaning |
| --- | --- |
| `component`, `run` | The profile's one source component and build alias |
| `branch` | The repository's configured default branch |
| `tagPrefix` | The fixed prefix applied to the exact source version |
| `tagTargetId` | An existing file-publication authority used for tag creation |
| `plan` | Installed pure template returning the source version and tag |
| `workflow` | Installed template composing scoped tag, run, observation and assembly operations |
| `publicationWorkflow` | Installed template composing publication for one separately approved candidate |

Native code supplies facts, verifies source and approval, bounds provider calls,
and retains effect journals and leases. Product DSL supplies the decisions and
ordering. A recipe receives no credential values, arbitrary connection settings
or approval-grant flag. The same authenticated stream serves the UI and named
DSL builtins; there is no separate release HTTP API.

The public entry points are `releasePrepareBuild`, `releaseBuilds`,
`releaseGetBuild`, `releaseStartBuild`, `releaseObserveBuild`,
`releaseResumeBuild` and `releasePublishBuild`. `releaseApproveCandidate`
remains separate. The existing candidate/profile APIs and legacy assembly plans
remain available independently of this optional build configuration.

## Legacy release-cut API

`releaseCut` and `releaseCutStatus` remain supported existing DSL forms. They are
not aliases for the saved candidate flow above, and this change does not retire
them or start a language deprecation window.

`releaseCut` computes a version from repository tags, reads root `VERSION`,
creates a tag at the reviewed `main` head, and publishes a GitHub Release. The
published-release event can open the native release pipeline. That legacy
publish-before-build order is unsuitable for a candidate whose file destinations
must still be drafts. Use the saved native flow for those releases.

The legacy API uses `MEMQL_RELEASE_REPO` and the repository-scoped GitHub App,
or an explicitly configured `MEMQL_GITHUB_RELEASE_TOKEN`. Owner authority is
checked before provider calls. Its dry run reads the repository without creating
a tag or Release:

```memql fragment
builtin releaseCut(bump: "patch", dryRun: true)
```

A real legacy cut requires the exact `expectedRepository`, `expectedSha` and
`expectedVersion` returned by that review. `version_file_stale` requires the
normal version-preparation PR; `tag_created_release_failed` preserves a partial
outcome for reconciliation. `releaseCutStatus(version: "vX.Y.Z")` separately
reads registry availability and does not publish, rebuild or select an
installation.

The legacy cut records its own `v1:cluster:releaseCut` history and audit. Neither
that history nor the presence of a tag replaces candidate publication receipts
or the signed release catalog. Protect immutable release tags with repository
rules and keep write credentials restricted to the configured repository.

### What each legacy refusal means

These codes belong to `releaseCut` and `releaseCutStatus`. They are not a list
of the saved build flow's reason codes. Read the operation's recorded outcome
before acting; a failed provider response alone does not prove that a write
never reached GitHub.

| Code | What happened and what to do |
| --- | --- |
| `release_candidate_required` | The legacy workflow has no checked candidate, or the real cut is missing `expectedRepository`, `expectedSha` or `expectedVersion`. Review a successful dry run and pass its exact values to the public cut operation; do not call private workflow steps out of order. |
| `release_candidate_changed` | The repository, main commit or next version differs from the reviewed dry run. Read and review a new dry run before authorizing a cut. This mismatch refuses before tag creation. |
| `release_repo_unconfigured` | `MEMQL_RELEASE_REPO` is missing or malformed, or GitHub returned 404 for a repository the credential cannot see. Have the operator verify the `owner/name` setting and the configured credential's access; a 404 does not distinguish a wrong name from hidden private content. |
| `credential_unavailable` | No usable repository credential resolved, the GitHub App could not obtain access, or GitHub returned 401/403. Have the operator verify the existing App installation and Contents read/write grant, or the explicitly configured `MEMQL_GITHUB_RELEASE_TOKEN` secret. Do not expose credential values in diagnostics. |
| `github_unreachable` | A request, response read or provider status failed. Inspect the named operation and current provider state. If a write may have been sent, establish the existing tag and Release outcome before another cut; do not infer absence from a timeout. |
| `ref_exists` | GitHub refused reference creation, normally because the tag already exists; another validation failure can also return 422. Inspect the existing reference and the bounded provider explanation, then refresh the plan. Do not overwrite or move a release tag. |
| `already_released_at_head` | The current main commit already carries a release tag. Use that release, or merge a reviewed source/version change before selecting another release commit. |
| `version_file_stale` | Root `VERSION` is absent or differs from the version the chosen bump would cut. Merge the ordinary version-preparation PR with the exact unprefixed version, or choose the correct bump, then review a fresh dry run. |
| `tag_created_release_failed` | Tag creation succeeded, but Release publication was not confirmed. Keep the recorded tag and source identity, inspect whether the Release exists, and have the operator reconcile that same tag. Do not start another cut or claim that the build was dispatched. |
| `no_release_tags` | The legacy bump algorithm found no `vX.Y.Z` history from which to compute a version. The owner must choose and establish the first release through a reviewed bootstrap procedure; this API does not invent a starting version. |
| `invalid_bump` | A cut received something other than `major`, `minor` or `patch`, or a status call received a malformed version. Use the declared bump enum or a status version such as `v1.2.3`. The DSL enum rejects invalid cut choices before the native handler. |
| `not_owner` | The call has no resolved cluster-owner identity. Use the authorized owner account; the native gate refuses before provider calls. A UI control cannot grant this role. |
| `version_not_cut` | This installation has no legacy cut record for the requested version. Inspect the correct installation or the candidate's publication history. Do not recut it or infer missing images merely to create a local history row. |
| `registry_check_failed` | The registry availability check failed. The response retains the previous status with `checkError`; it does not establish that images are present or absent. Resolve the reported registry access problem, then explicitly check again. |


### Opening a published release after an upgrade

A sealed release is history: reading it does not require the currently installed
publisher profile to match the profile that created it. New approval and
publication still require fresh matching authority. **Review installation
choices** carries the exact candidate and catalog digest into Cluster > Updates;
it never applies a release. The receiving installation independently validates
that selection and its configuration.
