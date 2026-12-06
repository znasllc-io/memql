# A promoted candidate counts as the source's deployed version (2026-12-06)

Approved by the owner on 2026-12-06 ("Per deploy (b)"). Short design: a
change to how one recorded fact is decided, with its readers following.

## Why

Every deploy the OS confirms, and every automatic run, publishes its web apps
as CANDIDATES (memql#5601). Promoting one (`promoteSiteCandidate`) re-points
the site and nothing else, and the pipeline skips `deployedVersion` for a run
that published only candidates. So since candidates arrived no OS deploy moves
`v1:platform:package.deployedVersion`, and the Deployables list and the source
view report "Update available" on every source forever, including one whose
live site serves the source's newest build (Callkey, 2026-12-06).

## The rule (option b, per deploy)

A source is deployed at a version once everything one deploy of that version
published is live.

- A deploy is a succeeded `v1:platform:packageDeployment`. What it published
  is each outcome naming a `bundleRef` (serving) or a `candidateRef`.
- An outcome is live while its site serves that bundle, or serves a bundle a
  NEWER run published to that site, whatever that run's status (the app moved
  forward; the deploy was not undone). A site no longer in the source
  (deleted, unbound) is ignored: its version is nothing a visitor of this
  source is served.
- The deployed version is the `sourceVersion` of the newest such deploy, by
  `startedAt`, among the source's newest fifty runs. A deploy that published
  no app (MemQL only) is live once it succeeded, as today, and so is one
  whose every app is gone. When no deploy qualifies the recorded version
  stands.
- Nothing is decided while any run of the source is publishing: a run writes
  sites before its row records what it published, so for that window a site
  serves a version no recorded run published. Nothing is decided either when
  the deploy that qualifies recorded no `sourceVersion`, rather than passing
  over it to an older one.
- `updateAvailable` is decided against that deploy exactly as the end of a
  run decides it today: the newest known version differs from the deployed
  one and from the upstream baseline that deploy recorded.

Consequences the owner accepted: one app's promotion in a two-app deploy does
not move the source until the other is promoted too; a rollback (whole source
or one app) moves the version back, and the source then reads "Update
available".

## Approaches considered

- (a) Per app: the source's version is the oldest any app serves. Rejected by
  the owner: a source whose one app is never redeployed would never read
  current.
- (b) Per deploy (chosen): above.
- (c) Any promotion: the newest promoted version wins. Rejected: it reads
  current while half of a deploy waits.

Mechanism: the rule is decided from STATE (what each site serves and what each
run published), never from the order events arrive in, so any number of
recomputations in any order converge on one answer.

## Where it is decided (engine)

One function in `component/packages` (`reconcileDeployedVersion`) reads the
package, its runs and its sites, decides, and writes the two fields only when
they change, through `recordPackageDeployedVersion`. It runs:

1. at the end of every succeeded run, after the run row is closed (replacing
   the direct write and the `candidatesOnly` skip);
2. after a whole-source rollback;
3. from a new engine automation on `node.updated` of `v1:platform:site` whose
   `packageId` is set, through a new internal-origin-only builtin. This is
   what catches a promotion, a one-app rollback from Versions, a site
   deletion, and the publish writes of a run on another node.

Multi-node (memql#5431): every read-modify-write of the two fields holds one
per-package Postgres advisory lock (`package-deployed-version:<id>`), reads
fresh (`memql.ContextWithFreshRead`) and stamps a version after the row it
read (`versionTime`). The update feeds write `updateAvailable` too, so they
take the same lock and read the deployed version fresh before deciding it.

Reads run as the deployment (`auth.ContextWithSystemActor`), because the
decision needs every run and site of the source whoever triggered it (an
automation runs as a reader); the write is stamped internal as every pipeline
write is.

## OS

- The list's word and the source view read the package row and follow it
  (the package fingerprint includes both fields, so the broadcast repaints).
- Every attempt (`EveryAttempt.tsx`, given the source's sites): a run that
  published only candidates reads "live" once EVERY candidate it published is
  what its site serves (`candidatesServed`), each app's chip says "promoted"
  or "candidate", and that run becomes the latest, so the run it replaced is
  offered "Roll back to this" (when it published serving versions; a
  whole-source rollback cannot re-point candidates, which stays out of scope).
  The reading is strict, from what the sites serve now: once a newer version
  moves an app on, a promoted run reads "candidate" again, since nothing
  records the promotion itself.
- `servedSourceVersion`, `updateWaitingFor` and `candidateIsServed` stay: they
  answer for ONE app, which still differs from the source during a partial
  promotion of a multi-app source. Their comments change to say so.

## Limits

- MemQL is not tracked: a MemQL-only deploy counts once it succeeded, and a
  rollback of MemQL alone does not move the version.
- A site serving a bundle no run in the newest fifty published (a zip or CI
  upload, or a very old build) holds back every deploy that published to it.
- Unbinding a site clears its `packageId`, which the automation's filter reads
  on the new row, so nothing is decided until the next run or site write.
- A run whose node died while publishing holds every decision until the
  abandoned-run sweep closes it and the next run or site write asks.
- The automation runs once per site write cluster-wide; a node lost mid-run
  leaves the fields as they were until the next run or site write.

## Verification

- `component/packages/deployed_version_test.go`: the rule case by case.
- `component/packages/deployed_version_db_test.go`: on a real database, a
  candidate of the newest version promoted on one engine and decided by the
  automation's builtin on another engine whose cache still holds the old rows;
  a one-app rollback and a re-promotion through the builtin; a whole-source
  rollback moving the version back.
- `clients/os/test/deployables/candidateDeploy.test.tsx` ("the source's
  history") and `build.test.tsx` (the fingerprint).
- Not verified: a live multi-replica cluster; the tests stand two engines on
  one database in one process.
