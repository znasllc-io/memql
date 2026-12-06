import { Concepts } from "@znasllc-io/memql-sdk-core/client";
import { RotateCcw, Undo2 } from "lucide-react";

import { Button, Caption, Chip, LiveList, EmptyState } from "../../../kit";
import { formatMoment } from "../../../kit/format";
import { OpenLogsButton } from "../../../logs/OpenLogs";
import type { LiveView } from "../../../live/liveView";
import { usePackageActions } from "../packages/actions";
import { BuildLog, ProblemNotice } from "../packages/ReportView";
import {
  candidateServed,
  candidatesServed,
  deploymentFingerprint,
  publishedOnlyCandidates,
  runIsScopedToApp,
  servingVersions,
  shortVersion,
  type DeploymentRow,
  type PackageRow,
} from "../packages/rows";
import type { PartsHeld } from "../parts";
import { Rail } from "./RailView";

// Every attempt: the append-only runs of this deployable's source, each with
// its own rail (design section A).
//
// ===========================================================================
// THE TIMELINE IS A RECORD, NOT A LOG
// ===========================================================================
// A deployment row is append-only past a terminal status, so this is the
// literal history of what was attempted -- it cannot be rewritten by the next
// attempt to look like it always went well. That is also what makes rollback
// possible: a prior row records the exact tuple to restore, and "Roll back to
// this" on a succeeded run that is not the latest is the whole-package
// rollback, restoring that row's tuple for every app it published.
//
// So each entry carries its own stage rail rather than a status word. "It
// failed" is a much smaller statement than "it failed at build, so every site
// is still serving what it was", and the second one is what tells somebody
// whether to worry. The parked run is listed as "waiting for you"; its report
// is what the What-it-is stop shows.

export function EveryAttempt({
  pkg,
  deployments,
  can,
  reseed,
  scopedApp,
  sites = [],
}: {
  pkg: PackageRow | null;
  /** The page's timeline view, newest first; null before the connection exists. */
  deployments: LiveView<DeploymentRow> | null;
  /** Rolling back to an attempt is `publish`; retrying a lost one is `deploy`. */
  can: PartsHeld;
  reseed: () => void;
  scopedApp?: string;
  /**
   * The source's sites as they stand, for which candidates were promoted.
   * Absent, no candidate reads as promoted, which is the reading this list
   * had before it was told.
   */
  sites?: readonly { bundleRef: string }[];
}) {
  // Its own write hook: a rollback refused here renders here.
  const actions = usePackageActions();
  const serving = servingVersions(sites);
  // A RUN THAT ONLY DEPLOYED CANDIDATES IS LIVE ONCE THEY ARE PROMOTED. Until
  // then it left every site serving what the run before it served, and it
  // reads as the candidate it made.
  const promoted = (d: DeploymentRow): boolean => publishedOnlyCandidates(d) && candidatesServed(d, sites);
  // THE NEWEST RUN THAT CHANGED WHAT IS SERVED (memql#5601), a promoted
  // candidate run included. Rolling back to it would change nothing, so it is
  // not offered; the run a promotion replaced is, which is the way back from
  // the promotion.
  const latest = deployments?.snapshot.rows.find((d) => !publishedOnlyCandidates(d) || promoted(d)) ?? null;

  return (
    <section className="os-report-part deployable-history">
      {pkg === null ? (
        <Caption>
          Open the app to see its versions.
        </Caption>
      ) : (
        <>
          <LiveList<DeploymentRow>
            source={deployments}
            rowId={(d) => d.id}
            fingerprint={deploymentFingerprint}
            label={`Deployments of ${pkg.name}`}
            emptyText="Nothing has been deployed yet. The first deploy shows you what it would do before it does it."
            emptyContent={<EmptyState title="No deployment attempts">Deploy an app from this source to see its history here.</EmptyState>}
            renderRow={(d) => (
              <article className="os-attempt" data-status={d.status}>
                <header className="os-attempt-head">
                  <span className="os-attempt-version os-mono">
                    {d.sourceVersion === "" ? "no version" : shortVersion(d.sourceVersion)}
                  </span>
                  <span className="os-caption">{formatMoment(d.startedAt || d.createdAt)}</span>
                  {/* A CANDIDATE RUN IS NOT "live" (memql#5601) until its
                      candidates are promoted: it succeeded and the live site
                      did not change, which is the whole point of it, so it
                      reads as what it made and keeps the quiet tone. Promoted,
                      it built what is live. */}
                  <span className="os-attempt-status" data-status={publishedOnlyCandidates(d) && !promoted(d) ? "candidate" : d.status}>
                    {publishedOnlyCandidates(d) && !promoted(d) ? "candidate" : statusWord(d.status)}
                  </span>
                  {d.automatic ? (
                    /* WHO STARTED IT (memql#4900). A run nobody clicked is
                       the one fact about an attempt its rail cannot show,
                       and the first one somebody looking at an unexpected
                       deploy needs. It sits BEFORE the controls because it
                       is a fact about the row rather than something to
                       press. */
                    <Chip
                      tone="muted"
                      title="This source's auto-deploy switch started this run: the push planned exactly what the last deploy planned."
                    >
                      automatic
                    </Chip>
                  ) : null}
                  {/* Every line of this attempt (epic memql#4895): the
                      pipeline stamps each one with the deployment as its
                      subject, so the Logs app narrowed to this row IS the
                      run's full log rather than the bounded tail the row
                      keeps. It moved here from PackageDetail, whose timeline
                      this replaced. */}
                  <OpenLogsButton iconOnly
                    subject={d.id}
                    subjectConcept={Concepts.PLATFORM_PACKAGE_DEPLOYMENT}
                    ariaLabel={`Logs of the ${d.sourceVersion === "" ? "unversioned" : shortVersion(d.sourceVersion)} deploy`}
                  />
                  {/* NOT TO A CANDIDATE RUN, promoted or not: its outcomes name
                      no serving version, so a rollback to it would re-point
                      nothing. */}
                  {!scopedApp && can.publish && d.status === "succeeded" && d.id !== latest?.id && !publishedOnlyCandidates(d) ? (
                    <Button
                      onClick={() => void actions.rollback(pkg.id, d.id).then(reseed)}
                      busy={actions.busy}
                      ariaLabel={`Roll back to ${shortVersion(d.sourceVersion)}`}
                    >
                      <Undo2 size={12} aria-hidden /> Roll back to this
                    </Button>
                  ) : null}
                  {can.deploy && d.status === "abandoned" && (!scopedApp || runIsScopedToApp(d, scopedApp)) ? (
                    /* RETRY, not Redeploy, and the two are different
                       promises (memql#4900). This one starts the run that
                       was LOST again, from the bytes it had already fetched,
                       so it deploys what that run was deploying rather than
                       whatever the branch holds now. The Head's Retry is the
                       other promise, which is why this one lives on the
                       attempt whose run it names. */
                    <Button
                      tone="primary"
                      onClick={() => void actions.retry(pkg.id, d.id).then(reseed)}
                      busy={actions.busy}
                      ariaLabel={`Retry the run of ${d.sourceVersion === "" ? "the unversioned source" : shortVersion(d.sourceVersion)} that was lost`}
                    >
                      <RotateCcw size={12} aria-hidden /> Retry
                    </Button>
                  ) : null}
                </header>
                <details className="deployable-attempt-detail"><summary>Build steps and output</summary>
                <Rail input={{ mode: "deploy", deployment: d }} />
                {d.error ? <ProblemNotice problem={d.error} tone="error" /> : null}
                <BuildLog tail={d.buildLogTail} />
                {d.deployables.length > 0 ? (
                  <ul className="os-attempt-sites">
                    {d.deployables.map((o) => (
                      <li key={o.name}>
                        <span className="os-report-name">{o.name}</span>
                        {o.hostname === "" ? null : <span className="os-mono">{o.hostname}</span>}
                        {o.created ? <Chip tone="accent">created</Chip> : null}
                        {candidateServed(o, serving) ? (
                          <Chip tone="muted" title="Deployed as the candidate, then promoted: the live site serves it.">
                            promoted
                          </Chip>
                        ) : (o.candidateRef ?? "") !== "" ? (
                          <Chip tone="muted" title="Deployed as the candidate: the live site kept serving its version.">
                            candidate
                          </Chip>
                        ) : null}
                        {o.refusal ? <Chip tone="muted">{o.refusal.code}</Chip> : null}
                      </li>
                    ))}
                  </ul>
                ) : null}
                </details>
              </article>
            )}
          />
          {actions.refusal ? <ProblemNotice problem={{ ...actions.refusal, fatal: true }} tone="error" /> : null}
        </>
      )}
    </section>
  );
}

/** What a deployment's status means, in the reader's terms rather than the
 *  state machine's. `succeeded` is the one worth translating: what a person
 *  cares about is that it is live. */
function statusWord(status: string): string {
  switch (status) {
    case "succeeded":
      return "live";
    case "refused":
      return "refused";
    case "failed":
      return "failed";
    case "awaiting_confirm":
      return "waiting for you";
    case "abandoned":
      // Not "failed" (memql#4900). The run stopped because this cluster lost
      // the node running it, and the row's own sentence says the rest.
      return "lost";
    default:
      return status.replace(/_/g, " ");
  }
}
