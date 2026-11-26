import { RecordList, RecordRow } from "../../../kit/RecordRow";
import { AlertTriangle, Box, FileCode2, Mail, Package as PackageIcon, Zap } from "lucide-react";

import { Chip, Chips, Notice } from "../../../kit";
import { copyFor } from "./refusals";
import type { AnalysisReport, ReportEmail, ReportProblem } from "./rows";

// The analysis report: what deploying this package would do.
//
// ===========================================================================
// THIS IS THE THING A PERSON READS BEFORE SAYING YES
// ===========================================================================
// The confirm gate is always present (design D12), and this is what stands
// behind it. So the report is not a diagnostic dump -- it is the answer to one
// question, asked in the order somebody asks it: what web apps will exist,
// what will this add to the cluster, and what is wrong with any of it.
//
// Two things it deliberately does NOT do:
//
//   * It never summarises a refusal. The server's sentence names the path, the
//     domain or the construct, and that is the fact that helps; this surface
//     supplies the headline and prints the sentence underneath, verbatim.
//   * It never hides the Go pack. A `bff/` that silently did not deploy is how
//     somebody concludes the platform ran their Go. It is reported, in place,
//     as a thing that was left out on purpose.

export function ReportView({ report, only, organization }: {
  report: AnalysisReport | null;
  only?: string;
  /** The name of the package's organization, which its emails are seeded into, when the caller knows it. */
  organization?: string;
}) {
  if (report === null) {
    return <p className="os-caption">No analysis has run for this deployment yet.</p>;
  }

  // WHEN THE FLOW IS ABOUT ONE APP, THE REPORT IS TOO.
  //
  // The analysis reads the whole tree, so its report names every app the
  // manifest declares -- correct for a whole-source deploy, and wrong for a
  // gate opened to deploy ONE app somebody had skipped: it listed the app they
  // were not deploying beside the one they were, under a heading counting
  // both, which reads as though the source were being added again.
  //
  // Only the app list narrows. What the source's MemQL adds is a fact about
  // the DEPLOY, not about one app: it is staged and rolled once for the run,
  // whichever apps it carries, and hiding it would be hiding something that
  // happens.
  const allDeployables = report.deployables ?? [];
  const deployables =
    only === undefined || only === "" ? allDeployables : allDeployables.filter((d) => d.name === only);
  const domains = (report.dslDomains ?? []).filter((d) => d.reserved !== true);
  const goPacks = report.goPacks ?? [];
  const problems = report.problems ?? [];
  const blocking = problems.filter((p) => p.fatal);
  // A PROBLEM ALREADY SHOWN ON ITS APP IS NOT SHOWN AGAIN. `rep.add` records
  // every problem on the report AND the per-deployable ones on their own
  // deployable, so a non-fatal problem scoped to an app is in both places --
  // and until `deployable_target_not_offered` arrived (epic memql#4885) the
  // only non-fatal problem was the Go pack's, which the foot of the report
  // suppressed by hand. The new one printed
  // "iOS is not offered on this cluster yet" twice on one screen: once inside
  // the mobile app's card, where it belongs, and once at the foot of the
  // report under the MemQL heading, which is about DSL domains and has nothing
  // to say about an iOS app. Found by looking at the rendered page; the diff
  // showed a filter that had been correct for its whole previous life.
  //
  // Keyed on (code, scope) rather than on the object, because the report is
  // JSON off a row and the two copies are separate values.
  const shownOnAnApp = new Set(
    (report.deployables ?? [])
      .filter((d) => d.problem !== undefined)
      .map((d) => `${d.problem?.code}|${d.problem?.scope ?? d.name}`),
  );
  // The same holds for the Go pack: its problem repeats the note the Go
  // section below draws, so it is left out while that section is there -- by
  // its code, and only it. The foot used to vanish whole beside a Go pack, and
  // every other note with it: a package with a bff/ was never told that its
  // dsl/memql.toml is read by nothing (epic memql#5356).
  const notes = problems.filter(
    (p) =>
      !p.fatal &&
      !shownOnAnApp.has(`${p.code}|${p.scope ?? ""}`) &&
      !(goPacks.length > 0 && p.code === "go_pack_not_deployable"),
  );

  return (
    <div className="os-report">
      {report.manifest?.campaigns ? <p className="os-caption">This package includes email configuration for {report.manifest.campaigns.domains.length} organization(s). Review and import it in Email → Settings; publishing these apps does not set up email.</p> : null}
      {blocking.length > 0 ? (
        <div className="os-report-problems">
          {blocking.map((p, i) => (
            <ProblemNotice key={`${p.code}-${i}`} problem={p} tone="error" />
          ))}
        </div>
      ) : null}

      <section className="os-report-part">
        <h4 className="os-report-heading">
          <Box size={12} aria-hidden /> Web apps <span className="os-head-meta">{deployables.length}</span>
        </h4>
        {deployables.length === 0 ? (
          /* Scoped to an app the report does not name, the old sentence was
             false in both directions: the package declares apps, and the one
             asked about is not among them. Say which. */
          <p className="os-caption">
            {only !== undefined && only !== "" && allDeployables.length > 0
              ? `This source no longer declares an app called ${only}.`
              : "This package declares no web apps."}
          </p>
        ) : (
          <RecordList as="ul" label="Declared records">
            {deployables.map((d) => (
              <li key={d.name} data-problem={d.problem ? "true" : "false"}>
                <RecordRow name={d.displayName || d.name} secondary={d.path} state={d.prebuilt ? "already built" : d.kind}>
                  <span>{d.buildPlan}</span>
                  {d.binding?.store ? <span>Production: {d.binding.store}</span> : null}
                  {d.testing?.binding?.store ? <span>Testing: {d.testing.binding.store}</span> : null}
                  {d.deployment?.slug ? <span>Address: {d.deployment.slug}</span> : null}
                  {d.deployment?.domains?.length ? <span>{d.deployment.domains.join(", ")}</span> : null}
                </RecordRow>
                {d.problem ? <ProblemNotice problem={d.problem} tone="error" /> : null}
              </li>
            ))}
          </RecordList>
        )}
      </section>

      <section className="os-report-part">
        <h4 className="os-report-heading">
          <FileCode2 size={12} aria-hidden /> MemQL this adds <span className="os-head-meta">{domains.length}</span>
        </h4>
        {domains.length === 0 ? (
          /* Not an absence to apologise for: it is the reason this deploy will
             be fast, and saying so here is what makes the skipped stages on
             the rail read as a design rather than a gap. */
          <p className="os-caption">None. Nothing restarts, and the deploy lands in seconds.</p>
        ) : (
          <RecordList as="ul" label="Declared records">
            {domains.map((d) => (
              <li key={d.domain} >
                <RecordRow name={d.domain} secondary={`${d.files} ${d.files === 1 ? "file" : "files"}`} />
                <Chips label={`What ${d.domain} adds`}>
                  {constructEntries(d.constructs).map(([kind, count]) => (
                    <Chip key={kind}>
                      {count} {plural(kind, count)}
                    </Chip>
                  ))}
                </Chips>
                {d.fleetWorkflows?.length ? (
                  <p className="os-caption">These workflows will use your machines: {d.fleetWorkflows.join(", ")}.</p>
                ) : null}
              </li>
            ))}
          </RecordList>
        )}
      </section>

      {report.email ? <EmailPart email={report.email} organization={organization} /> : null}

      {goPacks.length > 0 ? (
        <section className="os-report-part">
          <h4 className="os-report-heading">
            <PackageIcon size={12} aria-hidden /> Go, and where it goes instead
          </h4>
          {goPacks.map((g) => (
            <div key={g.path} className="os-report-item">
              <div className="os-report-item-head">
                <span className="os-report-name">{g.path}</span>
                {g.module ? <span className="os-caption">{g.module}</span> : null}
              </div>
              <p className="os-report-plan">{g.note}</p>
            </div>
          ))}
        </section>
      ) : null}

      {notes.length > 0 ? (
        <div className="os-report-problems">
          {notes.map((p, i) => (
            <ProblemNotice key={`${p.code}-${i}`} problem={p} tone="warn" />
          ))}
        </div>
      ) : null}
    </div>
  );
}

/**
 * What the deploy seeds into the package's organization (email as code): its
 * templates and brand kit, said once, and each file it will skip in the
 * engine's words. A skipped file never blocks the deploy, so it is a warning
 * beside the emails rather than a problem of the deploy.
 */
function EmailPart({ email, organization }: { email: ReportEmail; organization?: string }) {
  const parts = [
    email.templates > 0 ? `${email.templates} ${email.templates === 1 ? "template" : "templates"}` : "",
    email.kit ? "a brand kit" : "",
  ].filter((part) => part !== "");
  const forWhom = organization && organization.trim() !== "" ? organization : "the package's organization";
  const what = parts.length === 0 ? "Nothing to add" : parts.join(" and ");
  const skipped = email.problems ?? [];
  // What the deploy's seed stage did, once it ran: a line per file it was
  // sent, the files it already held counted, and a refusal as a warning. Its
  // paths are the email folder's own, so they read as the package spells them.
  const seeded = email.seeded ?? [];
  const done = seeded.filter((line) => line.outcome !== "failed");
  const refused = seeded.filter((line) => line.outcome === "failed");
  const unchanged = email.unchanged ?? 0;
  return (
    <section className="os-report-part" aria-label="Emails">
      <h4 className="os-report-heading">
        <Mail size={12} aria-hidden /> Emails
      </h4>
      <p className="os-caption">{`${what.charAt(0).toUpperCase()}${what.slice(1)} for ${forWhom}.`}</p>
      {skipped.length > 0 ? (
        <Notice tone="warn" sentence={`${skipped.length} ${skipped.length === 1 ? "file" : "files"} will be skipped:`}>
          <ul className="os-report-skipped">
            {skipped.map((p) => (
              <li key={p.path}>{`${p.path}: ${p.message}`}</li>
            ))}
          </ul>
        </Notice>
      ) : null}
      {done.length > 0 || unchanged > 0 ? (
        <ul className="os-report-skipped" aria-label="What this deploy did">
          {done.map((line) => (
            <li key={line.path}>{`email/${line.path}: ${line.message}`}</li>
          ))}
          {unchanged > 0 ? <li>{`${unchanged} ${unchanged === 1 ? "file" : "files"} not changed`}</li> : null}
        </ul>
      ) : null}
      {refused.length > 0 ? (
        <Notice tone="warn" sentence={`${refused.length} ${refused.length === 1 ? "file" : "files"} could not be seeded:`}>
          <ul className="os-report-skipped">
            {refused.map((line) => (
              <li key={line.path}>{`email/${line.path}: ${line.message}`}</li>
            ))}
          </ul>
        </Notice>
      ) : null}
      {email.note ? <Notice tone="warn" sentence={email.note} /> : null}
    </section>
  );
}

/**
 * ProblemNotice renders the server's own sentence, under a headline this build
 * recognises -- or under a neutral one when it does not.
 *
 * Exported because every surface that shows a refusal shows it this way: in
 * place, beside the control that produced it, never as a toast.
 */
export function ProblemNotice({ problem, tone }: { problem: ReportProblem | { code: string; message: string; scope?: string }; tone: "error" | "warn" }) {
  const copy = copyFor(problem.code);
  return (
    <Notice
      tone={tone}
      sentence={copy?.title ?? "This cluster refused"}
      detail={problem.message}
      next={copy?.next === "" ? undefined : copy?.next}
    >
      {problem.scope ? <Chip tone="muted">{problem.scope}</Chip> : null}
    </Notice>
  );
}

/** A build's own output, when there is one. Bounded server-side already. */
export function BuildLog({ tail }: { tail: string }) {
  if (tail.trim() === "") return null;
  return (
    <details className="os-report-log">
      <summary>
        <AlertTriangle size={12} aria-hidden /> Build output
      </summary>
      <pre>{tail}</pre>
    </details>
  );
}

/** The fast-path marker, for a run that skipped the build entirely. */
export function PrebuiltMark() {
  return (
    <span className="os-report-fast">
      <Zap size={11} aria-hidden /> already built
    </span>
  );
}

function constructEntries(constructs: Record<string, number> | undefined): [string, number][] {
  if (!constructs) return [];
  return Object.entries(constructs)
    .filter(([, n]) => n > 0)
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
}

function plural(kind: string, count: number): string {
  if (count === 1) return kind;
  if (kind.endsWith("y")) return `${kind.slice(0, -1)}ies`;
  return `${kind}s`;
}
