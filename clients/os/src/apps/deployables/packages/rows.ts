import { rowString, type Row } from "@znasllc-io/memql-sdk-core/client";

// The kit's LEAF rather than its barrel: page/rail.ts imports `sourceLabel`
// from here and is pure by contract, and the barrel re-exports every
// component the kit has, React included.
import { boolOr, flatten } from "../../../kit/rows";

// What the Packages surface reads, projected once.
//
// Both concepts are declared in dsl/platform/concepts.memql and both are
// BROADCAST (component/node/routing.go carries created + updated for each), so
// everything here is live with no polling: a deploy advances by writing its own
// status six times, and those writes are what a person watching a deploy is
// watching.

/** The tracked source (`dsl/platform/concepts.memql`). */
export const PACKAGE_CONCEPT = "v1:platform:package";

/** One deployment attempt -- the append-only timeline. */
export const DEPLOYMENT_CONCEPT = "v1:platform:packageDeployment";

export interface PackageRow {
  id: string;
  ownerUserId: string;
  accountId: string;
  name: string;
  sourceKind: string;
  repoUrl: string;
  repoRef: string;
  /** A v1:platform:sourceCredential id, or "" for a public repository. Never a value. */
  credentialId: string;
  sourceConnectionId?: string;
  sourceRemoved?: boolean;
  artifactId: string;
  deployedVersion: string;
  latestKnownVersion: string;
  updateAvailable: boolean;
  /** Whether a push deploys itself when the plan has not changed (memql#4900). */
  autoDeploy: boolean;
  /**
   * What the SOURCE says it contains, from the last analysis that read it.
   *
   * A SITE row means DEPLOYED; this means DECLARED, and the difference between
   * the two lists is the set of apps a person can still deploy. An app skipped
   * at the confirm gate is exactly that difference, and before this field
   * existed it had no row anywhere and was invisible in every surface.
   *
   * Empty for a source that has never been analyzed, which is honest: nothing
   * has read the tree yet.
   */
  declares: DeclaredDeployable[];
  /**
   * The declared apps this source's OWNER has chosen not to deploy.
   *
   * A name here means the app is listed and INERT: findable under its source,
   * not offered for deploy, and built by no run. Skipping at the confirm gate
   * and discarding a source-backed deployable both add to it; enabling is the
   * deliberate act that removes it.
   *
   * SEPARATE FROM `declares` because there are two authors. `declares` is what
   * the manifest says and the pipeline rewrites it wholesale on every
   * analysis, so intent kept there would be erased by the next run.
   */
  disabledDeployables: string[];
  status: string;
  createdAt: string;
}

/** One manifest deployable, as the package records it. No address: a skipped
 *  app is not asked where it lives until somebody deploys it. */
export interface DeclaredDeployable {
  displayName?: string;
  name: string;
  kind: string;
}

export function packageFromRow(row: Row): PackageRow {
  const flat = flatten(row);
  return {
    id: rowString(flat, "id"),
    ownerUserId: rowString(flat, "ownerUserId"),
    accountId: rowString(flat, "accountId"),
    name: rowString(flat, "name"),
    sourceKind: rowString(flat, "sourceKind"),
    repoUrl: rowString(flat, "repoUrl"),
    repoRef: rowString(flat, "repoRef"),
    credentialId: rowString(flat, "credentialId"),
    sourceConnectionId: rowString(flat, "sourceConnectionId"),
    sourceRemoved: boolOr(flat, "sourceRemoved", false),
    artifactId: rowString(flat, "artifactId"),
    deployedVersion: rowString(flat, "deployedVersion"),
    latestKnownVersion: rowString(flat, "latestKnownVersion"),
    updateAvailable: boolOr(flat, "updateAvailable", false),
    autoDeploy: boolOr(flat, "autoDeploy", false),
    declares: listOf<DeclaredDeployable>(flat, "declares").filter((d) => (d?.name ?? "") !== ""),
    disabledDeployables: listOf<string>(flat, "disabledDeployables").filter((n) => typeof n === "string" && n !== ""),
    status: rowString(flat, "status"),
    createdAt: rowString(flat, "createdAt"),
  };
}

/**
 * WHAT A PERSON WOULD CALL A CHANGE, and nothing that moves on a timer.
 *
 * This is the arrival cue's whole contract (`clients/os/README.md`): anything
 * named here announces itself, so a liveness field would turn the list into a
 * strobe. There is no `lastSeenAt` on this concept to get wrong -- but
 * `latestKnownVersion` and `updateAvailable` ARE written by a poll on a ten
 * minute cadence, and they are named here deliberately anyway. The engine's
 * feed only writes them when the upstream actually moved
 * (component/packages/feeds.go), so a flip is news by construction: it means
 * somebody pushed to the repository this package tracks, which is exactly the
 * thing a person wants to be told about.
 */
export function packageFingerprint(p: PackageRow): string {
  return [
    p.name,
    p.accountId,
    p.sourceKind,
    p.repoUrl,
    p.repoRef,
    p.credentialId,
    p.sourceConnectionId,
    p.sourceRemoved,
    p.deployedVersion,
    p.latestKnownVersion,
    p.updateAvailable ? "update" : "current",
    // A PERSON WOULD CALL ARMING THIS A CHANGE (memql#4900). It is the one
    // field here somebody else can flip -- a cluster owner, on a source they
    // share -- and the consequence is that pushes start deploying themselves.
    // Silence about that would be the wrong kind of quiet.
    p.autoDeploy ? "auto" : "manual",
    p.status,
  ].join(" ");
}

/**
 * What became of ONE app in a run -- one entry per manifest deployable, as
 * the concept promises, a skipped app included.
 *
 * THE THREE REFUSAL FIELDS ARE THREE DIFFERENT ANSWERS (memql#4887).
 * `refusal` is about the APP -- refused, or skipped as a kind this cluster
 * does not offer -- and carries no siteId. `accountRefusal` and
 * `domainRefusal` are about the optional PLACEMENT halves, applied after the
 * publish under the caller's own actor: the app IS live at its cluster
 * address and one of the two things asked for beside the address did not
 * land. Reading the three as one would report a deploy that succeeded as a
 * deploy that failed.
 */
export interface DeployableOutcome {
  name: string;
  siteId: string;
  hostname: string;
  bundleRef: string;
  /**
   * Set INSTEAD of `bundleRef` when this run published the app as its
   * CANDIDATE version (memql#5601): the live site kept serving what it served,
   * and a rollback to this run re-points nothing. Never both. Normalized to ""
   * by `deploymentFromRow`; optional only so an outcome built by hand (the
   * compose stop's stand-in for a run that has none) need not name it.
   */
  candidateRef?: string;
  version: string;
  created: boolean;
  refusal?: { code: string; message: string; scope?: string };
  /** The client tie that LANDED, when the placement named one. */
  accountId?: string;
  /** The client's own domain that LANDED, when the placement named one. */
  ownDomain?: string;
  accountRefusal?: { code: string; message: string; scope?: string };
  domainRefusal?: { code: string; message: string; scope?: string };
}

export interface DeploymentRow {
  cancelRequested?: boolean;
  id: string;
  packageId: string;
  sourceVersion: string;
  status: string;
  report: AnalysisReport | null;
  dslVersion: string;
  deployables: DeployableOutcome[];
  snapshotArtifactId: string;
  buildLogTail: string;
  /** Where this run built, and on which node (memql#4900). */
  builtOn: BuiltOn | null;
  error: { code: string; message: string; scope?: string } | null;
  requestedBy: string;
  /** True when the source's own switch started this run rather than a person. */
  automatic: boolean;
  /** The replica that ran the pipeline -- what the abandoned sentence names. */
  nodeId: string;
  /** The stage a lost run had reached, kept by the sweep before it closed the row. */
  stoppedAt: string;
  startedAt: string;
  finishedAt: string;
  /** When the running node last said it was alive. A HEARTBEAT: never in a fingerprint. */
  heartbeatAt: string;
  /**
   * The deployables this run was STARTED FOR. Empty means the whole source
   * (memql#4953).
   */
  scopedTo: string[];
  /**
   * The deployables this run publishes as their CANDIDATE version (memql#5601),
   * recorded when it opens and re-stamped at the confirm. At the gate an
   * explicit target on the confirming call wins and an omitted one keeps this,
   * so it is what a gate opens on. Filled by `deploymentFromRow` -- [] for a
   * run written before the field -- and optional only for hand-built rows.
   */
  candidates?: string[];
  /** The run this one was started from, when it is a retry (memql#4955). */
  fromDeploymentId: string;
  createdAt: string;
}

/** A terminal receipt proves staging, not that every service loaded the tree.
 * A skipped website must be explicit; a failed or missing website outcome is
 * not a successful MemQL-only installation. Unchanged DSL can carry a version
 * too, so this receipt does not by itself prove a new restart was requested. */
export function memqlOnlyStaged(run: DeploymentRow | null): boolean {
  if (!run || run.status !== "succeeded" || !run.dslVersion.trim() || !run.report) return false;
  if (!(run.report.dslDomains ?? []).some(domain => !domain.reserved && domain.domain.trim() && domain.files > 0)) return false;
  if (run.deployables.some(outcome => outcome.siteId || outcome.hostname || outcome.bundleRef || outcome.candidateRef || outcome.refusal?.code !== "deployable_skipped")) return false;
  return (run.report.deployables ?? []).every(app => run.deployables.some(outcome => outcome.name === app.name && outcome.refusal?.code === "deployable_skipped"));
}

/**
 * Whether this run restarts the cluster onto new MemQL: true, false, or null
 * when its record cannot say.
 *
 * THE ENGINE ROLLS ONLY A RUN THAT STAGES MEMQL DIFFERING FROM WHAT THE
 * CLUSTER RUNS (component/packages/pipeline.go, `stageAndRoll` in stages.go).
 * A run whose report names no MemQL, a run that publishes candidates (the
 * engine refuses one that carries a MemQL change) and a run the source's own
 * switch started never stage; a run whose MemQL is unchanged stages and skips
 * the roll. So this reads the plan the page already holds -- the report's
 * `dslDomains` and `dslChanges`, the run's `candidates` and `automatic` -- and
 * a run AT `rolling` is restarting whatever the plan said, because the engine
 * enters that stage only once staging found a change.
 *
 * NULL IS AN ANSWER, not a no: a run with MemQL whose analysis did not say
 * whether it changes anything (a report from before `dslChanges`, or a pointer
 * the analysis could not read), or a run whose report has not landed. A reader
 * then claims neither. Asserted in test/deployables/acts.test.ts.
 */
export function runRestartsTheCluster(run: DeploymentRow): boolean | null {
  if (run.status === "rolling") return true;
  if (run.report === null) return null;
  if ((run.report.dslDomains ?? []).every((domain) => domain.reserved === true)) return false;
  if (run.automatic || (run.candidates ?? []).length > 0) return false;
  return run.report.dslChanges ?? null;
}

/**
 * The source version this app's live site serves, read off the source's runs
 * (newest first), or "" when they do not show it.
 *
 * PER APP, which is why it is not `PackageRow.deployedVersion`. The engine
 * decides the source's version from what all of its apps serve
 * (component/packages/deployed_version.go): a deploy counts once EVERY app it
 * published is live, so a promoted candidate moves the source only when the
 * deploy's last candidate is promoted. One app's page reads what that app's
 * own site serves, and a source whose other app still waits on its candidate
 * does not hold this app back at the older version.
 *
 * The site row names the bundle it serves, and each run's outcome names the
 * bundle it published, as the serving version or as the candidate; the
 * newest run whose outcome names this site's bundle built what is live. A
 * bundle older than the runs the page holds, or one no run published (a zip,
 * a CI upload), answers "" rather than a guess.
 */
export function servedSourceVersion(site: { bundleRef: string }, runs: readonly DeploymentRow[]): string {
  const served = site.bundleRef.trim();
  if (served === "") return "";
  const built = runs.find((run) => run.deployables.some((o) => o.bundleRef === served || (o.candidateRef ?? "") === served));
  return built?.sourceVersion ?? "";
}

/**
 * Whether the source has a newer version than the one this app's live site
 * serves -- the promise "Deploy the update" makes, for THIS app.
 *
 * The source's `updateAvailable` is the engine's answer for the whole source,
 * and this only WITHDRAWS it for one app: when the runs show this app's live
 * site already serving the newest version, there is nothing to update here,
 * even while a sibling app of the same deploy still waits on its candidate
 * (which keeps the source's flag up, above). It never adds an offer the source
 * does not make -- a site serving an older build than the source's last deploy
 * was rolled back or skipped on purpose, and Redeploy is the word for deploying
 * the source again. When the runs cannot say what is served, the source's own
 * flag stands. Asserted in acts.test.ts and in the promoted-candidate cases of
 * candidateDeploy.test.tsx.
 */
export function updateWaitingFor(pkg: PackageRow, site: { bundleRef: string }, runs: readonly DeploymentRow[]): boolean {
  if (!pkg.updateAvailable) return false;
  const served = servedSourceVersion(site, runs);
  return served === "" || served !== pkg.latestKnownVersion;
}

/**
 * Whether the live site serves the candidate this run published for its app,
 * i.e. the candidate was promoted. A promoted candidate's run is no longer
 * "the live site is unchanged": it built what is live. Per app, as
 * `servedSourceVersion` is; `candidatesServed` is the whole run's answer.
 */
export function candidateIsServed(run: DeploymentRow | null, site: { bundleRef: string; packageDeployableName: string }): boolean {
  const served = site.bundleRef.trim();
  if (run === null || served === "") return false;
  return run.deployables.some((o) => o.name === site.packageDeployableName && (o.candidateRef ?? "") === served);
}

/**
 * Is this run about that app?
 *
 * EMPTY MEANS EVERY APP, which is what makes the field safe to read off a
 * timeline that predates it: a run written before scope existed answers yes,
 * and yes is what those runs were.
 *
 * Before the field, nothing could answer this at all, so every reader assumed
 * the source's newest run was about whatever it was looking at. It routinely
 * was not -- a redeploy from a deployable's page skips every sibling by name,
 * and the compose gate does the same for one declared app -- so a serving
 * `storefront` read itself as Building while `web` deployed, hid its own acts,
 * and offered a Cancel that killed the other app's run.
 *
 * Filtering on the run's `deployables` OUTCOMES is not a substitute: those are
 * written when the run CLOSES, and the window where the reading is wrong is
 * exactly the window where the run is still in flight.
 */
export function runCoversApp(run: DeploymentRow | null, app: string): boolean {
  if (run === null) return false;
  return run.scopedTo.length === 0 || run.scopedTo.includes(app);
}

/**
 * Whether a run was started FOR this app -- the STRICT reading of `scopedTo`,
 * and the deliberate opposite of `runCoversApp` on the empty case.
 *
 * The two answer different questions and disagree on exactly one input:
 *
 *   runCoversApp    -- "will this run's work include this app?" A whole-source
 *                      run will, so an empty `scopedTo` is YES.
 *   runIsScopedToApp -- "is this run ABOUT this app?" A whole-source run is
 *                      about the source, so an empty `scopedTo` is NO.
 *
 * The second is what lets a page decide whether somebody else's pending
 * question gets to speak for this deployable. Both live here, next to each
 * other, because two copies of a predicate that differ on one input is how
 * they end up differing on two.
 */
export function runIsScopedToApp(run: DeploymentRow | null, app: string): boolean {
  if (run === null || app === "") return false;
  return run.scopedTo.includes(app);
}

/**
 * Whether a run RECORDED `app` as one it publishes as a candidate (memql#5601)
 * -- what a parked gate opens on, since an omitted target at the confirm keeps
 * it. Distinct from `publishedAsCandidate`, which reads what a run DID.
 */
export function recordedAsCandidate(run: DeploymentRow | null, app: string): boolean {
  if (run === null || app === "") return false;
  return (run.candidates ?? []).includes(app);
}

/**
 * Whether this run published `app` as its CANDIDATE version (memql#5601): the
 * app's outcome names a candidateRef, so what the site serves did not change.
 */
export function publishedAsCandidate(run: DeploymentRow | null, app: string): boolean {
  if (run === null || app === "") return false;
  return run.deployables.some((o) => o.name === app && (o.candidateRef ?? "") !== "");
}

/**
 * Whether a run's publishes were ALL candidates -- at least one candidate and
 * no serving version. When it ended, such a run changed nothing a visitor is
 * served, and its outcomes name no serving version, so a whole-source
 * rollback to it would re-point nothing and it is never offered as a place to
 * roll back to. Whether its candidates were promoted since is
 * `candidatesServed`.
 */
export function publishedOnlyCandidates(run: DeploymentRow | null): boolean {
  if (run === null) return false;
  let candidates = 0;
  for (const o of run.deployables) {
    if (o.bundleRef !== "") return false;
    if ((o.candidateRef ?? "") !== "") candidates += 1;
  }
  return candidates > 0;
}

/**
 * The versions the source's sites serve now, for `candidateServed` and
 * `candidatesServed`. A version is stored under its own site's prefix
 * (component/edge/publish.go), so a version names its site and the set needs
 * no site ids: the spelling of an outcome's `siteId` is the engine's, and a
 * version is the same string on both rows.
 */
export function servingVersions(sites: readonly { bundleRef: string }[]): ReadonlySet<string> {
  return new Set(sites.map((site) => site.bundleRef.trim()).filter((ref) => ref !== ""));
}

/** Whether a site serves the candidate this outcome published: it was promoted. */
export function candidateServed(outcome: DeployableOutcome, serving: ReadonlySet<string>): boolean {
  const ref = (outcome.candidateRef ?? "").trim();
  return ref !== "" && serving.has(ref);
}

/**
 * Whether every candidate this run published is what its site serves now --
 * the run's candidates were promoted, so the run built what is live. The same
 * reading the engine makes of a deploy that published candidates
 * (component/packages/deployed_version.go), kept strict for what a person
 * reads: a candidate whose app has moved on to a newer version, or whose app
 * is gone, is not called served. A run with no candidate is not one.
 */
export function candidatesServed(run: DeploymentRow | null, sites: readonly { bundleRef: string }[]): boolean {
  if (run === null) return false;
  const serving = servingVersions(sites);
  let candidates = 0;
  for (const o of run.deployables) {
    if ((o.candidateRef ?? "") === "") continue;
    if (!candidateServed(o, serving)) return false;
    candidates += 1;
  }
  return candidates > 0;
}

/** Where a run built. `surface` is one of the three the engine declares. */
export interface BuiltOn {
  surface: string;
  nodeId?: string;
}

export interface AnalysisReport {
  manifest?: PackageManifest;
  name?: string;
  formatVersion?: number;
  sourceVersion?: string;
  deployables?: ReportDeployable[];
  dslDomains?: ReportDomain[];
  /**
   * Whether this plan would CHANGE the MemQL set the cluster runs (memql#5601):
   * true, false, or absent when the analysis did not say. The engine refuses a
   * candidate run whose MemQL changes, because staging it reaches everyone.
   */
  dslChanges?: boolean;
  goPacks?: ReportGoPack[];
  /**
   * The package's email/ folder (email as code): what the deploy seeds into the
   * package's organization, and each file it will skip. Absent for a package
   * with no email/ folder. Its problems never block the deploy.
   */
  email?: ReportEmail;
  problems?: ReportProblem[];
  ok?: boolean;
}

export interface ReportEmail {
  templates: number;
  kit: boolean;
  /** Each file the seed will skip, by its path in the package (email/...), with the engine's sentence. */
  problems: { path: string; message: string }[];
  /**
   * What the run's seeding_email stage did, recorded on its report once the
   * stage ran: absent on an analysis. `synced` says it looked at the
   * organization; `unchanged` counts the files it already held (not listed);
   * `seeded` is the seed's line for each file it was sent; `note` says why it
   * seeded nothing a person could expect it to.
   */
  synced?: boolean;
  unchanged?: number;
  seeded?: { path: string; outcome: string; message: string }[];
  note?: string;
}

export interface ReportDeployable {
  displayName?: string;
  deployment?: { slug?: string; domains?: string[] };
  resolutionTail?: string;
  name: string;
  kind: string;
  path: string;
  buildPlan: string;
  command?: string;
  output: string;
  prebuilt: boolean;
  assets?: Array<{ path: string; source: string; sha256: string; size: number }>;
  binding?: { store?: string };
  testing?: { binding?: { store?: string } };
  problem?: ReportProblem;
}

export interface ReportDomain {
  domain: string;
  constructs: Record<string, number>;
  files: number;
  reserved?: boolean;
  fleetWorkflows?: string[];
}

export interface ReportGoPack {
  path: string;
  module?: string;
  note: string;
}

export interface ReportProblem {
  code: string;
  message: string;
  scope?: string;
  fatal: boolean;
}

export function deploymentFromRow(row: Row): DeploymentRow {
  const flat = flatten(row);
  return {
    id: rowString(flat, "id"),
    packageId: rowString(flat, "packageId"),
    sourceVersion: rowString(flat, "sourceVersion"),
    status: rowString(flat, "status"),
    cancelRequested: boolOr(flat, "cancelRequested", false),
    report: objectOf<AnalysisReport>(flat, "report"),
    dslVersion: rowString(flat, "dslVersion"),
    // The engine omits unset outcome fields (for example a sibling skipped
    // during a scoped redeploy has only a name and refusal). Normalize them
    // at the read boundary, just like the enclosing deployment row, so a
    // historical non-publish cannot crash the live site's management page.
    deployables: listOf<Row>(flat, "deployables")
      .filter((outcome) => outcome !== null && typeof outcome === "object" && !Array.isArray(outcome))
      .map((outcome) => ({
        ...outcome,
        name: rowString(outcome, "name"),
        siteId: rowString(outcome, "siteId"),
        hostname: rowString(outcome, "hostname"),
        bundleRef: rowString(outcome, "bundleRef"),
        candidateRef: rowString(outcome, "candidateRef"),
        version: rowString(outcome, "version"),
        created: boolOr(outcome, "created", false),
      })),
    snapshotArtifactId: rowString(flat, "snapshotArtifactId"),
    buildLogTail: rowString(flat, "buildLogTail"),
    builtOn: objectOf<BuiltOn>(flat, "builtOn"),
    error: objectOf<{ code: string; message: string; scope?: string }>(flat, "error"),
    requestedBy: rowString(flat, "requestedBy"),
    automatic: boolOr(flat, "automatic", false),
    nodeId: rowString(flat, "nodeId"),
    stoppedAt: rowString(flat, "stoppedAt"),
    startedAt: rowString(flat, "startedAt"),
    finishedAt: rowString(flat, "finishedAt"),
    heartbeatAt: rowString(flat, "heartbeatAt"),
    scopedTo: listOf<string>(flat, "scopedTo"),
    candidates: listOf<unknown>(flat, "candidates").filter((n): n is string => typeof n === "string" && n !== ""),
    fromDeploymentId: rowString(flat, "fromDeploymentId"),
    createdAt: rowString(flat, "createdAt"),
  };
}

/**
 * A deployment row is APPEND-ONLY past a terminal status, so the only thing
 * that ever changes about one is which stage it has reached. That IS the
 * change a person is watching, so `status` is the fingerprint and there is
 * nothing else worth naming.
 *
 * `heartbeatAt` is the field that makes this worth restating (memql#4900). A
 * running deploy now writes it every fifteen seconds, and every one of those
 * writes broadcasts the whole row. Naming it here would turn a deploy into a
 * strobe -- the exact "a heartbeat is not news" failure `clients/os/README.md`
 * describes -- and the cue would then fire hardest for the run somebody is
 * already watching move.
 */
export function deploymentFingerprint(d: DeploymentRow): string {
  return d.status;
}

/**
 * What the Build stop says a run's build ran ON. Empty when the run never
 * reached the build stage, which reads as nothing rather than as a guess.
 *
 * EACH VALUE COMPLETES THE LABEL "Built", which is what fixes the wording:
 * the first draft said "built in this cluster's sandbox" and rendered as
 * "Built  built in this cluster's sandbox". A browser is what caught it --
 * jsdom asserts the string and never puts it beside its own label, and the
 * assertion that the value contains "sandbox" passed either way.
 */
export function buildSurfaceLabel(d: DeploymentRow): string {
  switch (d.builtOn?.surface) {
    case "prebuilt":
      return "before it got here -- the output was in the source";
    case "workbench":
      return "in this cluster's sandbox";
    case "fleet":
      return "on your own machine";
    default:
      return "";
  }
}

/** The set the engine declares, for the parity test. */
export const BUILD_SURFACES = ["prebuilt", "workbench", "fleet"] as const;

function objectOf<T>(row: Record<string, unknown>, key: string): T | null {
  const raw = row[key];
  if (raw === null || raw === undefined) return null;
  if (typeof raw === "object" && !Array.isArray(raw)) return raw as T;
  if (typeof raw === "string" && raw !== "") {
    try {
      const parsed: unknown = JSON.parse(raw);
      if (parsed !== null && typeof parsed === "object") return parsed as T;
    } catch {
      // A field that is not JSON is a field this surface cannot render, and
      // rendering nothing is the honest answer. Never a thrown parse error:
      // one unreadable report must not blank a whole timeline.
    }
  }
  return null;
}

function listOf<T>(row: Record<string, unknown>, key: string): T[] {
  const raw = row[key];
  if (Array.isArray(raw)) return raw as T[];
  if (typeof raw === "string" && raw !== "") {
    try {
      const parsed: unknown = JSON.parse(raw);
      if (Array.isArray(parsed)) return parsed as T[];
    } catch {
      // Same reasoning as objectOf.
    }
  }
  return [];
}

// ---------------------------------------------------------------------------
// Presentation
// ---------------------------------------------------------------------------

/** What this package's source IS, in the words a person used to add it. */
export function sourceLabel(p: Pick<PackageRow, "sourceKind" | "repoUrl" | "repoRef">): string {
  if (p.sourceKind === "repo") {
    const ref = p.repoRef === "" ? "default branch" : p.repoRef;
    return `${shortRepo(p.repoUrl)} at ${ref}`;
  }
  if (p.sourceKind === "artifact") return "uploaded zip";
  return "source unknown";
}

export function shortRepo(url: string): string {
  const trimmed = url
    .replace(/^https?:\/\//, "")
    .replace(/\.git$/, "")
    .replace(/\/$/, "");
  return trimmed.replace(/^github\.com\//, "");
}

/** A commit sha reads as its first seven characters; a tag reads as itself. */
export function shortVersion(v: string): string {
  const t = v.trim();
  if (t === "") return "";
  if (/^[0-9a-f]{16,}$/i.test(t)) return t.slice(0, 7);
  return t;
}

export const PENDING_DEPLOYMENT_STATUSES = new Set([
  "analyzing", "awaiting_confirm", "building", "staging_dsl", "rolling", "seeding_email", "publishing",
]);

export interface CampaignPackage {
  azure: { tenantId?: string; subscriptionId: string; resourceGroup: string; createResourceGroup?: boolean; resourceGroupLocation?: string; dataLocation: string };
  domains: Array<{ organization: string; domain: string; emailService: string; communicationService: string; sender?: { username: string; displayName: string; replyTo?: string }; dns?: Array<{ purpose: string; name: string; type: string; value: string; ttl: number }> }>;
}

export interface PackageManifest {
  campaigns?: CampaignPackage;
  formatVersion: number;
  name: string;
  deployables: Array<{ name: string; displayName?: string; path: string; kind: string; build?: {command?: string; output?: string}; binding?: {store?: string}; testing?: {binding?: {store?: string}}; deployment?: {slug?: string; domains?: string[]}; resolutionTail?: string; assets?: ReportDeployable["assets"] }>;
}

export function deployableLabel(d: {name: string; displayName?: string}): string {
  return d.displayName?.trim() || d.name;
}
