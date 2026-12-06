import { InlineSkeleton } from "../../../kit/ContentSkeleton";
import { Versions, type VersionState } from "./Versions";
import type { SiteVersion } from "../packages/calls";
import { AvailableVersion } from "./AvailableVersion";
import { IconButton } from "../../../kit/IconButton";
import type { ReactNode } from "react";
import { AppWindow, Building2, ChevronRight, FileArchive, GitBranch, Globe, Hammer, ArrowUpRight, Link, Shapes, ShoppingBag, SlidersHorizontal } from "lucide-react";
import { Button, Caption, Notice, useLiveView } from "../../../kit";
import { ActivityTarget } from "../../../kit/SemanticActivity";
import { accountNameFrom, type AccountRow } from "../../accounts/rows";
import { domainFromRow, isListedDomain } from "../domains";
import { candidateIsServed, publishedAsCandidate, shortVersion, sourceLabel, updateWaitingFor, type DeploymentRow, type PackageRow } from "../packages/rows";
import { boundStoreId, previewStoreId, bundleForm, type SiteRow } from "../rows";
import { kindLabel } from "../targets";
import { useCustomDomains } from "../useCustomDomains";
import { railFor, type RailInput } from "./rail";
import { storeConnection, storeLabel } from "../store/rows";
import type { PreviewReadiness } from "../preview/rows";
import { PreviewSection } from "../preview/PreviewSection";
import { NO_PARTS, type PartsHeld } from "../parts";
import { useStore, useStoreVerdict } from "../store/useStore";
import { connectedStoreWord } from "../store/verdict";
import { DeployTargetChoice, type DeployChoice } from "./DeployTargetChoice";

export type WorkspaceDetail = "source" | "whatItIs" | "whereItLives" | "build" | "runtime" | "statistics" | "statisticsList" | "access" | "store" | "reviews" | "wholesale" | "storeStatistics" | "visit" | "version";

export function DeployableWorkspace({ site, pkg, run, runs, can, accounts, canDomains, canStore, timelineState, timelineError, onRetryRead, onInspect, onOpenSource, onOpenSourceSettings, onOpenVersion, onUpdate, deployChoice, readiness = null }: {
  onUpdate?: () => void;
  onOpenSourceSettings?: () => void;
  /** The engine's readiness answer, read once by the page; the Store slot's connection comes from it. */
  readiness?: PreviewReadiness | null;
  /** Where a parked gate's version goes (memql#5601), when the gate may choose. */
  deployChoice?: DeployChoice;
  site: SiteRow; pkg: PackageRow | null; run: DeploymentRow | null; accounts: AccountRow[];
  /** This source's whole timeline, for the versions this deployable has published. */
  runs?: readonly DeploymentRow[];
  /** The parts this session holds, for the Preview section's own acts. */
  can?: PartsHeld;
  canDomains: boolean; canStore: boolean; timelineState: string; timelineError: string; onRetryRead: () => void;
  onInspect: (detail: WorkspaceDetail) => void; onOpenSource: () => void;
  /** Opens one version's page, from its row under Versions. */
  onOpenVersion: (version: SiteVersion, state: VersionState, served: boolean) => void;
}) {
  const storefront = site.kind === "shopify_storefront";
  const storeId = storefront ? boundStoreId(site) : "";
  const input: RailInput = { mode: "standing", site, pkg, run, app: site.packageDeployableName };
  const build = railFor(input).stages.find(s => s.id === "build");
  const failed = run !== null && ["failed", "refused", "abandoned", "cancelled"].includes(run.status);
  // THE ATTEMPT THAT WENT OUT AS THE CANDIDATE (memql#5601) says so in its own
  // words: "Finished" alone would read as a new live version, and the one
  // thing that matters about this attempt is that the live site did not move.
  // ONCE THE CANDIDATE IS PROMOTED it did move, onto this attempt's build, and
  // "the live site is unchanged" would be false: it reads as finished again.
  const candidateAttempt = run !== null && run.status === "succeeded" && publishedAsCandidate(run, site.packageDeployableName) && !candidateIsServed(run, site);
  const knownTimeline = timelineState === "live" || timelineState === "ready";
  return <>
    <div className="deployable-workspace-heading"><Caption>{kindLabel(site.kind)}</Caption></div>
    <section className="deployable-composition" aria-label="Source, deployable and connections">
      <ActivityTarget target={`deployables:${site.id}:source`} className="deployable-source-bank">
        <span className="deployable-piece-label">Source</span>
        <button className="deployable-source-piece" type="button" aria-label={pkg ? `Open ${sourceLabel(pkg)}` : "Source details"} onClick={pkg ? onOpenSource : () => onInspect("source")}>
          {pkg?.sourceKind === "repo" ? <GitBranch size={22} aria-hidden /> : <FileArchive size={22} aria-hidden />}
          <strong>{pkg ? sourceLabel(pkg) : site.packageId ? "Source unavailable" : "Built files"}</strong>
          {pkg?.sourceKind === "repo" ? null : <small>{pkg ? "Source ZIP from Files" : bundleForm(site.bundleRef).replace(/-/g, " ")}</small>}
          {pkg ? <small>{pkg.declares.length} declared app{pkg.declares.length === 1 ? "" : "s"}</small> : null}
          <ChevronRight className="deployable-piece-chevron" size={14} aria-hidden />
        </button>
      </ActivityTarget>
      <ActivityTarget target={`deployables:${site.id}:app`} className="deployable-object">

        <div className="deployable-object-title">{site.kind === "shopify_storefront" ? <ShoppingBag size={17} aria-hidden /> : <AppWindow size={17} aria-hidden />}<span>App configuration</span></div>
        <button type="button" className="deployable-piece-chip" onClick={() => onInspect("whatItIs")}><Shapes size={14} aria-hidden />Build settings</button>
        {pkg?.sourceKind === "repo" && !site.systemOwned ? onOpenSourceSettings ? <button type="button" className="deployable-piece-chip" onClick={onOpenSourceSettings} aria-label={`${pkg.autoDeploy ? "Automatic" : "Manual"} deployment — repository settings in Pipelines`}><GitBranch size={14} aria-hidden />{pkg.autoDeploy ? "Automatic" : "Manual"} deployment<ArrowUpRight size={14} aria-hidden /></button> : <Caption>{pkg.autoDeploy ? "Automatic" : "Manual"} deployment</Caption> : null}
        {!site.systemOwned ? <button type="button" className="deployable-piece-chip" onClick={() => onInspect("runtime")}><SlidersHorizontal size={14} aria-hidden />App values <span>{Object.keys(site.settings).length}</span></button> : null}
      </ActivityTarget>
      <div className="deployable-connections">
        {/* THE STORE IS A CONNECTION, NOT A BUILD SETTING (epic memql#5530).
            It used to be a chip inside App configuration, pointing at the
            What-it-is stop -- which is the BUILD REPORT, and neither what a
            store is nor where it is configured. Every slot in this column
            answers one question, "what is this thing connected to", and a
            Shopify store is the most consequential answer a storefront has.

            ABSENT, NOT DISABLED, when the grants do not reach it
            (DESIGN.md rule 12). The store row reads at developer and
            above, so somebody without `execute app:deployables/store` would
            be shown a slot the engine then serves nothing into -- a refusal
            rendered as an empty panel. */}
        {storefront && canStore ? <StorePiece storeId={storeId} testingId={previewStoreId(site)} onClick={() => onInspect("store")} siteId={site.id} readiness={readiness} /> : null}
        <ActivityTarget target={`deployables:${site.id}:address`}><Piece icon={<Globe size={18} aria-hidden />} label="Cluster address" detail={site.hostname || "No address recorded"} onClick={() => onInspect("whereItLives")} /></ActivityTarget>
        {canDomains ? <DomainPiece site={site} onClick={() => onInspect("whereItLives")} /> : null}
        <ActivityTarget target={`deployables:${site.id}:client`}><Piece icon={<Building2 size={18} aria-hidden />} label="Client" detail={accountNameFrom(accounts, site.accountId) || (site.accountId ? "Client name unavailable" : "The cluster")} onClick={() => onInspect("whereItLives")} /></ActivityTarget>
      </div>
    </section>
    <section className="deployable-versions" aria-label="Serving version and latest attempt">
      <header><h3>Versions</h3></header>
      {pkg ? <AvailableVersion key={pkg.id} pkg={pkg} update={updateWaitingFor(pkg, site, runs ?? [])} onUpdate={onUpdate} /> : null}
      <Versions site={site} runs={runs ?? []} onOpenVersion={onOpenVersion} />
      {pkg ? <div className="deployable-version-row"><span><Hammer size={14} aria-hidden />Latest attempt</span><div><strong>{run ? candidateAttempt ? "Deployed as candidate" : attemptWord(run.status) : knownTimeline ? "No attempt yet" : "History unavailable"}</strong><small>{run ? [shortVersion(run.sourceVersion), candidateAttempt ? "the live site is unchanged" : build?.reason].filter(Boolean).join(" · ") : timelineState === "loading" || timelineState === "seeding" ? <InlineSkeleton label="Loading deployment history" /> : "Deploy an update to start a new attempt"}</small></div>{run ? <IconButton label="Latest attempt details" onClick={() => onInspect(run.status === "awaiting_confirm" ? "whatItIs" : "build")}><ArrowUpRight size={16} aria-hidden /></IconButton> : null}</div> : null}
      {deployChoice ? <DeployTargetChoice {...deployChoice} /> : null}
      {failed && site.status === "live" ? <Caption>The latest attempt did not replace the published version.</Caption> : null}
      {pkg && timelineError ? <Notice tone="error" sentence="Deployment history could not be read." detail={timelineError}><Button onClick={onRetryRead}>Try again</Button></Notice> : null}
    </section>
    {/* Storefront testing lives with its two store connections. Other app
        kinds keep their version preview on this page. */}
    {!site.systemOwned && !storefront ? <PreviewSection site={site} runs={runs ?? []} can={can ?? NO_PARTS} onOpenStore={() => onInspect("store")} /> : null}
  </>;
}

function Piece({ icon, label, detail, onClick }: { icon: ReactNode; label: string; detail: ReactNode; onClick: () => void }) {
  return <button type="button" className="deployable-slot" onClick={onClick}>{icon}<span><strong>{label}</strong><small>{detail}</small></span><ChevronRight size={13} aria-hidden /></button>;
}

function DomainPiece({ site, onClick }: { site: SiteRow; onClick: () => void }) {
  const { source } = useCustomDomains();
  const view = useLiveView(source, `workspace-domains:${site.id}`, rows => rows.map(domainFromRow).filter(d => d.siteId === site.id && isListedDomain(d)));
  const rows = view?.snapshot.rows ?? [];
  const ready = view?.snapshot.state === "live";
  const detail = view?.snapshot.error ? "Could not read domains" : rows.length ? rows.map(d => `${d.hostname}${d.status === "live" ? "" : ` · ${d.status.replace(/_/g, " ")}`}`).join(", ") : ready ? "Add a domain" : <InlineSkeleton label="Loading domains" />;
  return <ActivityTarget target={`deployables:${site.id}:domains`}><Piece icon={<Link size={18} aria-hidden />} label="Custom domains" detail={detail} onClick={onClick} /></ActivityTarget>;
}

/**
 * The Store slot, showing the store's own domain.
 *
 * IT READS THE STORE, and it can afford to: this workspace is drawn for ONE
 * deployable, not once per row in the list, so the read is one per page. The
 * domain is what somebody came to check -- an opaque row id under a slot
 * labelled "Store" tells them only that a binding exists, which they can see
 * from the slot being drawn at all.
 *
 * FOUR STATES AND THEY ARE DIFFERENT ANSWERS, and a connected store's is
 * the verdict's word. Nothing bound reads Not
 * connected. Publication and Shopify connection are independent.
 * A read in flight says so. A store that reads back gets its domain and its
 * state. A store that does not read back is NOT drawn as unbound -- that
 * would hide a real misconfiguration behind a state that looks deliberate.
 * It reads "Store unavailable", as the Store page and the Visit page do, and
 * never "not on this cluster": the store row answers zero rows to a caller
 * below developer (D3), so an empty read cannot tell a store that is gone from
 * one this caller may not read.
 */
function StorePiece({ storeId, testingId, siteId, onClick, readiness }: { storeId: string; testingId: string; siteId: string; onClick: () => void; readiness: PreviewReadiness | null }) {
  const bound = useStore(storeId);
  const testing = useStore(testingId);
  const connection = storeId ? bound : testing;
  // ONE READING OF "CONNECTED", THE STORE PAGE'S (memql#5626, #5638): the
  // engine says whether the edge serves this store's Storefront token, and the
  // row says whether Shopify uninstalled the app or purged the store. Unknown
  // until the engine has answered, and never Connected by default.
  const served = readiness === null ? null : storeId ? readiness.storeHasStorefrontToken : readiness.previewStoreHasStorefrontToken;
  const state = connection.store === null ? null : storeConnection(connection.store, served);
  // WHERE THE STORE IS CONNECTED, THE VERDICT SAYS WHETHER IT IS RECORDED
  // (U7): Recording, Starting, Paused, Needs attention, or Not connected over a
  // row that still reads connected; "Status unknown" when it could not be read
  // or named no state. Never "Connected" (ruling 39).
  const verdict = useStoreVerdict(storeId || testingId);
  const connectedWord = connectedStoreWord(verdict.verdict, verdict.state);
  const word = state === "connected" ? connectedWord : state === "uninstalled" ? "Uninstalled" : state === "redacted" ? "Data removed" : state === "unknown" || state === null ? "" : "Setup needed";
  const pending = state === "unknown" || (state === "connected" && connectedWord === "");
  const detail =
    !storeId && !testingId
      ? "Not connected"
      : connection.state === "failed"
        ? "The store could not be read"
        : connection.store !== null
          ? <>{[storeLabel(connection.store), storeId ? "" : "Testing", connection.store.isDevelopment ? "Sandbox" : "", word].filter((part) => part !== "").join(" \u00b7 ")}{pending ? <InlineSkeleton label="Loading store status" /> : null}</>
          : connection.state === "read"
            ? "Store unavailable"
            : <InlineSkeleton label="Loading store" />;
  const needsSetup = (!storeId && !testingId) || connection.state === "failed" || (connection.state === "read" && state !== null && state !== "connected" && state !== "unknown") || (state === "connected" && verdict.verdict?.state === "needs attention");
  return <ActivityTarget target={`deployables:${siteId}:store`}><button type="button" className="deployable-slot" onClick={onClick} data-os-setup={needsSetup ? "" : undefined}><ShoppingBag size={18} aria-hidden /><span><strong>Store</strong><small>{detail}</small></span><ChevronRight size={13} aria-hidden /></button></ActivityTarget>;
}

export function attemptWord(status: string): string {
  const words: Record<string, string> = { succeeded: "Finished", abandoned: "Lost", refused: "Refused", failed: "Failed", cancelled: "Cancelled", analyzing: "Analyzing", awaiting_confirm: "Waiting for review", building: "Building", staging_dsl: "Staging definitions", rolling: "Restarting cluster", seeding_email: "Seeding emails", publishing: "Putting files in place" };
  return words[status] ?? (status ? `Unknown state: ${status}` : "State unavailable");
}
