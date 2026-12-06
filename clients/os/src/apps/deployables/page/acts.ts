import type { ActionBarTone } from "../../../kit/ActionBar";
import type { DeployTarget } from "../packages/calls";
import {
  runCoversApp,
  runIsScopedToApp,
  runRestartsTheCluster,
  updateWaitingFor,
  type DeploymentRow,
  type PackageRow,
} from "../packages/rows";
import type { DeployablePart, PartsHeld } from "../parts";
import type { PreviewRefusal } from "../preview/rows";
import type { SiteRow } from "../rows";
import { siteIsBuilt, siteStateDetail, siteStateWord } from "../words";
import { TERMINAL_RUN_STATUSES } from "./rail";

// acts.ts -- WHAT A DEPLOYABLE OFFERS, given what it is (epic memql#4937,
// design section D; DESIGN.md rule 12; the vocabulary of 2026-09-05 D1).
//
// ===========================================================================
// PURE, BECAUSE THE TABLE IS THE FEATURE
// ===========================================================================
// The whole design of the action bar is which acts a state offers and which it
// does not, so that is what gets asserted -- with no DOM, no connection and no
// render. Two negative cases carry more of it than any positive one: a DRAFT
// yields no Archive, and a system-owned row yields no acts at all.
//
// ===========================================================================
// AN ILLEGAL ACT IS ABSENT, NEVER DISABLED
// ===========================================================================
// This is the bug fix, not a preference. Before this, a draft rendered an
// ENABLED "Archive this deployable" that `validateSiteStatusTransition`
// refuses -- archiving admits `disabled` alone -- and the draft had no control
// anywhere that could reach `disabled`. The only lifecycle control a draft
// offered was one the engine rejected. Deriving the acts from the state is
// what makes that unrepresentable.
//
// ===========================================================================
// A SOURCE'S APP AND A STANDALONE ARE TWO LADDERS (2026-09-05, D2 and D4)
// ===========================================================================
// A standalone deployable's bundle is its only copy, so it climbs the D10
// ladder: Offline -> Archived (the name is kept) -> Delete (the name is
// released). A source's app is reproducible from its source, so it has ONE
// destructive act from every state, Deactivate, which releases the address
// and puts the app back on the source's off-list -- and it is never archived.
// The state words are the same on both; the acts beside them differ.
//
// ===========================================================================
// EVERY ACT NAMES THE PART IT NEEDS (epic memql#5289, task memql#5305)
// ===========================================================================
// `requires` sits beside each act rather than in a parallel table, so the
// act and its part cannot drift apart. `actsFor` withholds an act whose part
// the effective set does not hold -- ABSENT, never disabled, which is rule
// 12 again: a person granted `deploy` and not `publish` sees Deploy and no
// Go live, and the engine refuses `capability_not_held` if a stale shell
// reaches it anyway. The mapping is the design record's table: going live,
// pausing and rolling back are `publish`; starting, retrying or stopping a
// run is `deploy`; every destructive act and its plain inverse is `retire`.

/** The act names, as a closed set. One name, one promise, everywhere. */
export type ActName =
  | "Discard"
  | "Go live"
  | "Take offline"
  | "Archive"
  | "Restore"
  | "Delete"
  | "Deactivate"
  | "Deploy"
  | "Deploy to sandbox"
  | "Deploy the update"
  | "Redeploy"
  | "Retry the deploy"
  | "Promote the candidate"
  | "Cancel";

export interface ActSpec {
  name: ActName;
  tone?: "primary" | "danger" | "quiet";
  /** The part of Deployables this act needs. Withheld when the set lacks it. */
  requires: DeployablePart;
}

export interface BarReading {
  /** The state, in the words a person uses. */
  state: string;
  /** What that state means, in one clause. */
  detail: string;
  tone: ActionBarTone;
  /** The acts legal from this state, primary LAST. At most three. */
  acts: ActSpec[];
  /**
   * Why Go live is absent from a state that would offer it, in the engine's
   * own words -- present only when the engine refused it and the person holds
   * the part to take it. The bar draws no reason (its detail ellipsizes); the
   * page draws this beside the way to the act that clears it.
   */
  withheld?: PreviewRefusal;
}

export interface ActsInput {
  site: SiteRow;
  /** The source, when the deployable came from one. */
  pkg: PackageRow | null;
  /**
   * THIS APP'S newest run, whatever its status -- not the source's
   * (memql#4953). It used to be the source's, and every branch below then
   * answered about the wrong thing: a serving deployable read Building while a
   * sibling deployed, hid its own acts, and offered a Cancel that killed the
   * other app's run. `runForApp` is what selects it.
   */
  run: DeploymentRow | null;
  /**
   * The source's runs, newest first, as the page holds them. Read for which
   * version THIS app's live site serves, so the forward act stops naming an
   * update the site already serves -- a promoted candidate included -- while a
   * sibling app of the same deploy still holds the source's flag up
   * (`updateWaitingFor`). Absent or empty, the source's own `updateAvailable`
   * decides.
   */
  runs?: readonly DeploymentRow[];
  /**
   * A run of the SAME SOURCE, in flight, that is not this app's.
   *
   * Present so that fixing the reading above does not lose what its being
   * wrong was accidentally providing. While any run of a source is in flight,
   * every app of that source used to read "Building" and offer no way to start
   * another -- which was a false statement AND the only thing stopping two
   * concurrent runs of one source. There is no gate for that in the engine,
   * and the roll is per-source: it rewrites one pointer and restarts the
   * cluster onto it, so two runs racing there is not a thing to let somebody
   * discover.
   *
   * So the app keeps its own state and its own words, and the acts that would
   * START a run are absent until the source is free -- absent rather than
   * disabled, which is rule 12.
   */
  siblingRun?: DeploymentRow | null;
  /** The parts this session holds. Presentation over the engine's own gate. */
  can: PartsHeld;
  /**
   * What the engine says is legal about this deployable's candidate version
   * (epic memql#5531), or absent when the readiness has not landed.
   *
   * ABSENT IS NOT "NO" WITH A DIFFERENT NAME -- it offers no act, which is the
   * same outcome, but it says so because the read has not answered rather than
   * because the engine refused. The bar draws no reason either way; the Preview
   * section draws the refusal, which is where a person can act on it.
   *
   * THE SHELL DOES NOT DECIDE THIS. Whether the serving binding names a
   * development store is a field on a row a browser cannot read, so
   * `sitePreviewReadiness` answers -- from the same functions the write guard
   * refuses with, so an act offered here is one the engine will accept.
   */
  preview?: {
    hasCandidate: boolean;
    canPromote: boolean;
    /**
     * Whether the engine would take this deployable live. A storefront can
     * open for design review with no store or a readable development store.
     */
    canGoLive: boolean;
    goLiveRefusal: PreviewRefusal;
  } | null;
  /** True while this deployable's own delete is still tearing its domains down. */
  deleting?: boolean;
  /** The domain the teardown is releasing right now, for the progress line. */
  releasing?: string;
  /**
   * Where the person chose to put the version a parked gate would deploy
   * (memql#5601): the serving version, the default and what every deploy did
   * before, or the candidate. It names the gate's act, and only where
   * `candidateTargetOffered` holds -- anywhere else it is ignored, so a choice
   * left over from another state can never relabel a deploy.
   */
  deployTarget?: DeployTarget;
}

/**
 * The stages a run can still be stopped at.
 *
 * MIRRORS component/packages' CancellableStage, and the mirroring is
 * deliberate rather than lazy: the engine is the authority and refuses the ask
 * from `staging_dsl` on, so this is presentation over a server-side law -- the
 * same relationship every other gate in this app has to its guard. A CLOSED
 * list of what is allowed, so a stage added later is safe by default.
 */
const CANCELLABLE = new Set(["analyzing", "awaiting_confirm", "building"]);

/**
 * Terminal deployment statuses. A run at one of these is not running.
 *
 * READ FROM THE RAIL, never listed again here. This was a second copy, and
 * when `cancelled` arrived only this one learned about it -- so the bar called
 * a cancelled run finished while the rail beside it drew the same run as still
 * moving, at the same moment on the same row. Two answers to one question is
 * the bug; the list is not.
 */
const TERMINAL = new Set(TERMINAL_RUN_STATUSES);

export function runIsMoving(run: DeploymentRow | null): boolean {
  return run !== null && run.status !== "" && !TERMINAL.has(run.status);
}

export function runIsCancellable(run: DeploymentRow | null): boolean {
  return run !== null && CANCELLABLE.has(run.status);
}

/**
 * This app's newest run out of a source's timeline, newest first.
 *
 * The whole of memql#4953's client half is choosing correctly here rather than
 * taking `rows[0]`.
 */
export function runForApp(runs: readonly DeploymentRow[], app: string): DeploymentRow | null {
  return runs.find((run) => runCoversApp(run, app)) ?? null;
}

/**
 * A run of the same source, ACTUALLY RUNNING, that this app's page is not
 * about.
 *
 * A PARKED RUN IS NOT IN FLIGHT and does not hold the source. `runIsMoving`
 * answers "not terminal", which `awaiting_confirm` satisfies -- but a run at
 * the gate is waiting for a PERSON: nothing is executing, nothing is holding
 * the pointer, and withholding a sibling's Redeploy over it would mean one
 * unanswered gate froze every other app of the source until somebody found it.
 * The hazard this guards is two runs racing at the ROLL, which a parked run
 * has not reached and may never reach.
 */
export function siblingRunInFlight(
  runs: readonly DeploymentRow[],
  app: string,
): DeploymentRow | null {
  return (
    runs.find(
      (run) => !runCoversApp(run, app) && runIsMoving(run) && run.status !== "awaiting_confirm",
    ) ?? null
  );
}

/** The part each act needs, said once. */
const PART_OF: Readonly<Record<ActName, DeployablePart>> = {
  Discard: "retire",
  "Go live": "publish",
  "Take offline": "publish",
  Archive: "retire",
  Restore: "retire",
  Delete: "retire",
  Deactivate: "retire",
  Deploy: "deploy",
  // DEPLOY, AND THE CHOICE IS OFFERED ONLY WITH PREVIEW TOO. The engine checks
  // `deploy` for the run's upload and `preview` for writing candidateRef
  // (component/packages/production.go), and one act names one part -- so
  // `candidateTargetOffered` is where the second is asked, before the act
  // can exist at all.
  "Deploy to sandbox": "deploy",
  "Deploy the update": "deploy",
  Redeploy: "deploy",
  "Retry the deploy": "deploy",
  // PROMOTING IS A PUBLISH ACT, not a preview one, and the line is epic
  // memql#5531's: preparing a candidate and exercising it against a
  // development store changes nothing the public sees, while promoting is what
  // makes the public see it. So `preview` grants the first and `publish` grants
  // the second, and a person may hold one without the other.
  "Promote the candidate": "publish",
  Cancel: "deploy",
};

/** An act with its part named, so a reading never lists one without it. */
function spec(name: ActName, tone?: ActSpec["tone"]): ActSpec {
  return tone === undefined ? { name, requires: PART_OF[name] } : { name, tone, requires: PART_OF[name] };
}

/** Withhold every act whose part the set does not hold. Absent, never disabled. */
function heldOnly(acts: ActSpec[], can: PartsHeld): ActSpec[] {
  return acts.filter((act) => can[act.requires]);
}

/**
 * The acts that would start a new run, as a closed set.
 *
 * Withheld while a sibling's run is in flight. Every other act on the bar
 * changes THIS site's own state -- going live, going offline, archiving,
 * deactivating, discarding -- and none of them touches the source's pointer,
 * so none of them has to wait for a deploy of a different app to finish.
 */
const STARTS_A_RUN = new Set<ActName>(["Deploy", "Deploy to sandbox", "Deploy the update", "Redeploy", "Retry the deploy"]);

/**
 * The line a busy source's other apps show INSTEAD of their own detail.
 *
 * It replaces rather than appends, and it is short, because `.os-actbar-detail`
 * ellipsizes: a clause explaining why a button is missing, cut off half way,
 * is worse than no clause. The state word and its dot already say the app is
 * live, so this says the one thing they do not -- what it is waiting for.
 */
function busyClause(sibling: DeploymentRow): string {
  const other = sibling.scopedTo.length === 1 ? sibling.scopedTo[0] : "another app from this source";
  return `waiting for ${other}'s deploy to finish`;
}

/**
 * Whether this deployable has a state of its own to be described BY.
 *
 * `live` and `disabled` both mean it has been on the internet -- serving, or
 * deliberately taken offline. A draft has no such answer yet, so a run at the
 * gate is the most relevant thing about it.
 */
function hasServed(site: SiteRow): boolean {
  return site.status === "live" || site.status === "disabled";
}

/**
 * Whether a parked run was started FOR this deployable.
 *
 * `scopedTo` names the apps a run is for and is EMPTY for a whole-source run
 * (and absent on every row written before the field existed). A gate about
 * this app is this page's business and speaks for it even when the app is
 * serving -- it is a redeploy somebody is being asked to confirm. A
 * whole-source gate is the SOURCE's business: it says nothing about whether
 * this app is live, and it is answered from the source's own page.
 */
function gateIsAboutThisApp(run: DeploymentRow, site: SiteRow): boolean {
  return runIsScopedToApp(run, site.packageDeployableName);
}

/**
 * Whether the gate may deploy its version AS THE CANDIDATE (memql#5601) --
 * the live site keeping what it serves while the new version is previewed.
 *
 * EVERY CONDITION IS ONE THE ENGINE HOLDS OR ONE THE PROMISE NEEDS:
 *
 *   - a gate parked FOR this deployable: a whole-source gate is the source's
 *     business, answered from its own page;
 *   - LIVE: "keep serving what it serves" is the whole promise, and a draft or
 *     an offline deployable serves nobody -- deploying to its serving version
 *     puts nothing in front of anyone;
 *   - not a storefront: its Testing and Production serve one build, so a
 *     storefront candidate would be served by nothing, and the engine refuses
 *     one (`storefront_has_no_candidate`);
 *   - not system-owned, and from a source (a parked run is a source's);
 *   - `deploy` AND `preview`: the engine checks the first for the upload and
 *     the second for the candidate write.
 *
 * ABSENT RATHER THAN DISABLED where any fails (DESIGN.md rule 12): the gate
 * then offers today's Deploy and nothing else.
 */
export function candidateTargetOffered(input: Pick<ActsInput, "site" | "pkg" | "run" | "can">): boolean {
  const { site, pkg, run, can } = input;
  if (run === null || run.status !== "awaiting_confirm" || !gateIsAboutThisApp(run, site)) return false;
  if (!["live", "draft"].includes(site.status) || site.systemOwned || !["spa","static","shopify_storefront"].includes(site.kind)) return false;
  if (!fromSource(site, pkg)) return false;
  return can.deploy && can.preview;
}

/**
 * Why the gate's version cannot be deployed as the candidate, or "".
 *
 * A PLAN THAT CHANGES THE CLUSTER'S MEMQL CANNOT BE HELD BACK. MemQL is staged
 * and rolled for the WHOLE cluster whatever an app's target is, so a candidate
 * deploy of a MemQL change would reach every visitor the moment it lands --
 * and the engine refuses one. The parked run's report says whether the plan
 * changes the active set (`dslChanges`), and the answer is read here:
 *
 *   - true: unavailable, and the reason is the change;
 *   - false: offered, though the package ships MemQL -- a product bundle
 *     usually ships its MemQL unchanged, and hiding the choice there would
 *     hide it in the common case;
 *   - absent (an older run, or an analysis that did not say): the
 *     conservative reading, unavailable whenever the package ships MemQL at
 *     all. A reserved domain is a fatal problem that never parks, so it is
 *     not counted.
 *
 * The engine's refusal, if it comes anyway, renders in place with its remedy.
 */
export function candidateBlockedReason(run: DeploymentRow | null): string {
  const report = run?.report ?? null;
  if (report?.dslChanges === false) return "";
  if (report?.dslChanges === true) {
    return "Not available for this version: it changes the MemQL this cluster runs, which takes effect for everyone as soon as it is deployed.";
  }
  const domains = (report?.dslDomains ?? []).filter((d) => d.reserved !== true).map((d) => d.domain);
  if (domains.length === 0) return "";
  return `Not available for this version: it includes MemQL (${domains.join(", ")}), and any change to it takes effect for the whole cluster as soon as it is deployed.`;
}

/** The gate, mentioned beside a state word that stays true. */
function gateClause(read: BarReading): BarReading {
  return { ...read, detail: `${read.detail} -- a deploy for this source is waiting for you` };
}

/** What the bar reads and offers. The whole of DESIGN.md rule 12 for this app. */
export function actsFor(input: ActsInput): BarReading {
  const offered = withGoLiveAnswered(withPromotion(reading(input), input), input);
  const read = holdWhileTheSourceIsBusy({ ...offered, acts: heldOnly(offered.acts, input.can) }, input.siblingRun ?? null);
  // The gate did not get to be the state; it still gets to be mentioned, or a
  // person on this page would have no sign that one is waiting at all.
  const parked =
    input.run !== null &&
    input.run.status === "awaiting_confirm" &&
    hasServed(input.site) &&
    !gateIsAboutThisApp(input.run, input.site);
  return parked ? gateClause(read) : read;
}

/**
 * Offer the promotion, when there is a candidate and the engine would accept it.
 *
 * IT BECOMES THE PRIMARY ACT, because it is what the person came for: somebody
 * looking at a deployable with a candidate has already exercised it, and the
 * one thing left is to put it in front of shoppers. The forward deploy act
 * stays on the bar and stops being primary -- two primaries is no primary.
 *
 * AT MOST THREE ACTS (rule 12), so the destructive one is dropped rather than
 * the promotion when the bar is full. Deactivating a deployable that has a
 * candidate waiting is not what somebody came to this bar to do, and the act is
 * one click away again the moment the candidate is promoted or withdrawn.
 *
 * ABSENT WHEN THE ENGINE WOULD REFUSE, never disabled -- and the REASON is
 * drawn by the Preview section rather than here, because a bar detail
 * ellipsizes and a refusal cut off half way is worse than no refusal at all.
 */
function withPromotion(read: BarReading, input: ActsInput): BarReading {
  const preview = input.preview ?? null;
  if (preview === null || !preview.hasCandidate || !preview.canPromote) return read;
  if (input.site.systemOwned || input.deleting === true) return read;
  // A run in flight owns the bar, and a promotion during a roll would race the
  // pointer that run is rewriting.
  if (runIsMoving(input.run)) return read;
  const promote = spec("Promote the candidate", "primary");
  // The key is DROPPED rather than set undefined: `tone` is optional, and an
  // explicit undefined is a different value from an absent one under the
  // strict optional-property checking this client compiles with.
  const quieted = read.acts.map((act): ActSpec => (act.tone === "primary" ? { name: act.name, requires: act.requires } : act));
  const room = quieted.length < 3 ? quieted : quieted.filter((act) => act.tone !== "danger").slice(0, 2);
  return { ...read, acts: [...room, promote] };
}

/**
 * Offer Go live only where the engine would accept it (Connect Shopify, D5).
 *
 * THE SHELL DOES NOT DECIDE THIS EITHER. Whether a storefront is connected is
 * a fact about a store row, so `sitePreviewReadiness` answers -- from the same
 * function the write guard refuses with. A storefront whose answer has not
 * landed is offered nothing yet, as the promotion is; a NON-storefront is not
 * made to wait, because that rule never refuses one and waiting would only
 * hide a legal act. Once the answer is in, it decides for every kind.
 *
 * ABSENT, never disabled, and the reason is carried as `withheld` -- only for
 * a person holding `publish`, since a reason for an act somebody could not
 * take anyway is noise.
 */
function withGoLiveAnswered(read: BarReading, input: ActsInput): BarReading {
  if (!read.acts.some((act) => act.name === "Go live")) return read;
  const preview = input.preview ?? null;
  const legal = preview !== null ? preview.canGoLive : input.site.kind !== "shopify_storefront";
  if (legal) return read;
  const acts = read.acts.filter((act) => act.name !== "Go live");
  return preview !== null && preview.goLiveRefusal.code !== "" && input.can.publish
    ? { ...read, acts, withheld: preview.goLiveRefusal }
    : { ...read, acts };
}

/**
 * Withhold the run-starting acts while a sibling's deploy is in flight, and
 * say so in the line that already explains the state.
 *
 * The state word and the tone are UNCHANGED: a live deployable is still live
 * while another app of its source deploys, and saying otherwise is the defect
 * this is part of fixing.
 */
function holdWhileTheSourceIsBusy(read: BarReading, sibling: DeploymentRow | null): BarReading {
  if (sibling === null) return read;
  const acts = read.acts.filter((act) => !STARTS_A_RUN.has(act.name));
  if (acts.length === read.acts.length) return read;
  return { ...read, acts, detail: busyClause(sibling) };
}

/** Whether this deployable came from a source, and so climbs the app ladder rather than the standalone one. */
function fromSource(site: SiteRow, pkg: PackageRow | null): boolean {
  return pkg !== null || site.packageId !== "";
}

function reading(input: ActsInput): BarReading {
  const { site, pkg, run } = input;
  if (site.status === "") return { state: "Unknown", detail: "This cluster did not report a recognized serving state.", tone: "none", acts: [] };

  // A SYSTEM-OWNED ROW GETS NO ACTS AT ALL -- not disabled ones. The seeded
  // MemQL OS sites are exempt from the lifecycle entirely and the server
  // refuses those writes whoever asks; the bar states what it is and offers
  // nothing, which is the courtesy on top of the guard.
  if (site.systemOwned) {
    return {
      state: siteStateWord(site),
      detail: siteStateDetail(siteStateWord(site), site.hostname),
      tone: siteStateWord(site) === "Live" ? "live" : siteStateWord(site) === "Unavailable" ? "paused" : "none",
      acts: [],
    };
  }

  // DELETING IS A STATE, because the teardown is asynchronous: the
  // reconciliation sweep takes the certificate and route away on its own
  // schedule. Dropping the row the instant the delete is asked would show
  // somebody a name they cannot reuse yet.
  if (input.deleting) {
    return {
      state: "Deleting",
      detail: siteStateDetail("Deleting", input.releasing ?? ""),
      tone: "busy",
      acts: [],
    };
  }

  // A PARKED RUN IS WAITING FOR THE PERSON, not for the cluster, so it is not
  // "in flight" in the sense the next branch means. Its two acts are the two
  // answers it is waiting for: deploy what the report describes, or stop.
  //
  // Cancel is FIRST and Deploy is the primary, because the gate exists to be
  // passed -- somebody who opened it meant to deploy. The report itself is on
  // the What-it-is stop, which `openStopFor` opens for exactly this status.
  //
  // A GATE SPEAKS ONLY FOR A DEPLOYABLE THAT HAS NOTHING TO SAY FOR ITSELF, or
  // one the gate was opened FOR. A run parked at the confirm gate is waiting
  // for a PERSON: nothing is executing, and it decides nothing about an app
  // that is already on the internet. This branch used to run before
  // `site.status`, so a deployable live at its address -- five green marks on
  // its rail -- read "Ready to deploy" and offered Cancel and Deploy.
  if (run !== null && run.status === "awaiting_confirm" && (!hasServed(site) || gateIsAboutThisApp(run, site))) {
    return {
      state: "Ready to deploy",
      detail: "this deploy is waiting for you -- the report above is what it would do",
      tone: "paused",
      // THE ACT CARRIES THE CHOICE IN ITS NAME, so what the click does is on
      // the button rather than only in a control somewhere above it.
      acts: [
        spec("Cancel", "danger"),
        ...(site.systemOwned || !["spa", "static", "shopify_storefront"].includes(site.kind)
          ? [spec("Deploy", "primary")]
          : input.can.preview && candidateBlockedReason(run) === "" ? [spec("Deploy to sandbox", "primary")] : []),
      ],
    };
  }

  // A RUN IN FLIGHT OWNS THE BAR. Cancel is the only act, and once the build
  // is done there is not even that -- the engine's last cancel checkpoint is
  // between the build and the stage, and the bar says so rather than offering
  // a control the engine refuses (`pastTheBuild` says what follows).
  // ...and it is not MOVING either, so it must not fall through to the branch
  // below: `runIsMoving` answers "not terminal", which a parked run satisfies,
  // and that branch would hand a live deployable "Waiting for you" and a lone
  // Cancel. Nothing is executing at a gate. Either the branch above spoke for
  // it, or the deployable's own state does.
  if (runIsMoving(run) && run !== null && run.status !== "awaiting_confirm") {
    const cancellable = runIsCancellable(run);
    return {
      state: stageWord(run.status),
      detail: cancellable ? "stopping is safe until the build finishes" : pastTheBuild(run),
      tone: "busy",
      acts: cancellable ? [spec("Cancel", "danger")] : [],
    };
  }

  // A READER SEES THE STATE AND NO ACTS: every act below names its part, and
  // `actsFor` withholds the ones the set lacks. The engine decides the
  // writes; this only declines to draw controls somebody cannot use.

  // A REFUSED OR FAILED LAST RUN NAMES THE ACT, whatever the site's own state
  // is. A live deployable whose last deploy broke is still serving the version
  // before it -- so the honest word is Retry, not "Deploy the update": there
  // is no update, there is an attempt that did not land.
  const lastRunBroke = run !== null && (run.status === "refused" || run.status === "failed");
  const app = fromSource(site, pkg);
  const word = siteStateWord(site);
  // THE DESTRUCTIVE ACT, by ladder. A source's app deactivates from every
  // state; a standalone climbs Offline -> Archive -> Delete, with Discard for
  // a draft that never served (D5: nobody is using a draft, so the pause that
  // lets people notice has nobody to notify).
  const off: ActSpec = app ? spec("Deactivate", "danger") : spec("Discard", "danger");

  switch (site.status) {
    case "live":
      return {
        state: word,
        detail: lastRunBroke
          ? `${siteStateDetail(word, site.hostname)}; the latest attempt did not replace the published version`
          : siteStateDetail(word, site.hostname),
        tone: word === "Live" ? "live" : word === "Unavailable" ? "paused" : "none",
        acts: [spec("Take offline"), spec(lastRunBroke ? "Retry the deploy" : nextDeployName(pkg, site, input.runs ?? []), "primary")],
      };
    case "disabled":
      return {
        state: word,
        // The engine's own distinction, kept where the state word no longer
        // carries it: a deployable taken offline on purpose answers 503, so a
        // visitor is told it is temporarily away rather than that it never
        // existed.
        detail: siteStateDetail(word, site.hostname),
        tone: "paused",
        acts: [app ? spec("Deactivate", "danger") : spec("Archive"), spec("Go live", "primary")],
      };
    case "archived":
      // A source's app is never archived any more (D2); a row that IS -- one
      // the old cascade left behind -- offers Deactivate, which is what frees
      // the name it is still holding. A standalone offers the fourth rung.
      return {
        state: word,
        detail: siteStateDetail(word, site.hostname),
        tone: "none",
        acts: [app ? spec("Deactivate", "danger") : spec("Delete", "danger"), spec("Restore", "primary")],
      };
    default: {
      // DRAFT: Not deployed, or Built. Neither serves, and the forward act is
      // the one thing each is waiting for -- files, or the word.
      if (siteIsBuilt(site)) {
        return {
          state: "Built",
          detail: lastRunBroke
            ? "the last deploy did not finish; the version before it is in place, not live"
            : siteStateDetail("Built", site.hostname),
          tone: "none",
          acts: [off, spec(lastRunBroke ? "Retry the deploy" : "Go live", "primary")],
        };
      }
      return {
        state: "Not deployed",
        detail: lastRunBroke
          ? "the last deploy did not finish, and nothing is in place"
          : siteStateDetail("Not deployed", site.hostname),
        tone: "none",
        acts: [off, spec(lastRunBroke ? "Retry the deploy" : "Deploy", "primary")],
      };
    }
  }
}

/**
 * What the forward act is called on a live deployable.
 *
 * THREE DIFFERENT PROMISES, THREE DIFFERENT WORDS -- which is the whole reason
 * there is one Retry in this app now instead of six:
 *
 *   Redeploy            a source with nothing newer upstream. Deploying it
 *                       again does the same thing again, and saying "Deploy
 *                       the update" would name an update that does not exist.
 *   Deploy the update   a source the poll has seen move past what this app's
 *                       live site serves. There IS something newer, and this
 *                       is what fetches it.
 *   Deploy              a hand-made deployable, whose next version is a zip
 *                       somebody picks rather than anything to fetch.
 *
 * "Past what this app's live site serves" is `updateWaitingFor`: the source's
 * own flag answers for the whole source, which moves to a deploy's version
 * only once every app that deploy published is live, a promoted candidate
 * included (component/packages/deployed_version.go), so the runs say when THIS
 * app's live site already serves the newest version.
 */
function nextDeployName(pkg: PackageRow | null, site: SiteRow, runs: readonly DeploymentRow[]): ActName {
  if (pkg === null) return "Deploy";
  return updateWaitingFor(pkg, site, runs) ? "Deploy the update" : "Redeploy";
}

/**
 * Why a run past its last cancel point has no Cancel, and what it does to the
 * cluster from here.
 *
 * ONLY A RUN THAT ROLLS SAYS THE CLUSTER RESTARTS. This used to be one sentence
 * for every run, and on 2026-12-06 it told the owner a site-only deploy (and a
 * candidate deploy of a website whose MemQL was unchanged) was restarting the
 * cluster while no engine Deployment restarted at all. The answer is the run's
 * plan (`runRestartsTheCluster`); where the plan cannot say, neither is claimed.
 * The stage itself is the state word beside this, so it is not repeated here.
 */
function pastTheBuild(run: DeploymentRow): string {
  switch (runRestartsTheCluster(run)) {
    case true:
      return "past the point where stopping is safe -- this deploy restarts the cluster onto its new MemQL and will finish on its own";
    case false:
      return "past the point where stopping is safe -- nothing restarts, and it will finish on its own";
    default:
      return "past the point where stopping is safe, and it will finish on its own";
  }
}

/** A run's stage, in the reader's terms rather than the state machine's. */
export function stageWord(status: string): string {
  switch (status) {
    case "analyzing":
      return "Analyzing";
    case "awaiting_confirm":
      return "Waiting for you";
    case "building":
      return "Building";
    case "staging_dsl":
      return "Staging MemQL";
    case "rolling":
      return "Rolling";
    case "seeding_email":
      return "Seeding emails";
    case "publishing":
      return "Putting files in place";
    default:
      return "Deploying";
  }
}
