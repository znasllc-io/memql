import { FlaskConical, Globe } from "lucide-react";
import { Button, Caption, Notice, RecordList, RecordRow } from "../../../kit";
import type { PartsHeld } from "../parts";
import { liveUrlFor, type SiteRow } from "../rows";
import { shortRef, type PreviewReadiness } from "../preview/rows";

/** Opens the stable website destinations. The sandbox authenticates on arrival. */
export function VisitPage({ site, can, readiness, readinessError, onWritten, onOpenStore }: {
  site: SiteRow;
  can: PartsHeld;
  readiness: PreviewReadiness | null;
  readinessError: string;
  onWritten: () => void;
  onOpenStore: () => void;
}) {
  const productionUrl = readiness?.productionUrl || liveUrlFor(site.hostname);
  const version = readiness?.candidateRef || readiness?.bundleRef || "";
  const storefront = site.kind === "shopify_storefront" && !readiness?.visitOnly;

  const canTest = readiness?.canVisitSandbox === true;

  const testingState = !readiness ? "Reading" : !readiness.sandboxMember ? "Access required" : !readiness.visitOnly && !version && !canTest ? "No version yet" : !canTest ? "Needs attention" : !storefront ? "Ready" : readiness.previewStoreId ? "Connected" : "Design preview";
  const productionState = site.status !== "live" ? "Not published" : !readiness || !storefront ? "Published" : readiness.storeId ? "Published" : "Design preview";
  return <>
    <RecordList as="ul" label="Website destinations">
      <RecordRow icon={<FlaskConical size={18} aria-hidden />} name="Sandbox" secondary={storefront ? readiness?.previewStoreDomain || "No store connected" : readiness?.testingUrl} state={testingState} tone={canTest ? "accent" : "muted"} label="Open testing website" onOpen={canTest && readiness ? () => window.open(readiness.testingUrl, "_blank", "noopener,noreferrer") : undefined} />
      <RecordRow icon={<Globe size={18} aria-hidden />} name="Production" secondary={!storefront ? productionUrl : !readiness ? "Reading store connection…" : readiness.storeDomain || (readiness.storeId ? "Store unavailable" : "No production store connected")} state={productionState} label="Open production website" onOpen={site.status === "live" ? () => {
        window.open(productionUrl, "_blank", "noopener,noreferrer");
      } : undefined} />
    </RecordList>
    {version ? <Caption>Sandbox build {shortRef(version)}</Caption> : null}
    {readiness?.sandboxCalls === false ? <Caption>Calls are not available on the sandbox.</Caption> : null}
    {readinessError ? <Notice tone="error" sentence="Store connections could not be read."><Button onClick={onWritten}>Try again</Button></Notice> : null}
    {readiness?.sandboxMember && !canTest && readiness.previewRefusal.code ? <Notice sentence="Testing needs attention." detail={readiness.previewRefusal.message}>{can.store ? <Button onClick={onOpenStore}>Open store settings</Button> : null}</Notice> : null}
  </>;
}
