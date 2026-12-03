import { useRef, useState } from "react";
import { FlaskConical, Globe } from "lucide-react";
import { Button, Caption, Notice, RecordList, RecordRow } from "../../../kit";
import type { PartsHeld } from "../parts";
import { liveUrlFor, type SiteRow } from "../rows";
import { shortRef, type PreviewReadiness } from "../preview/rows";
import { usePreviewWrites } from "../preview/usePreview";

/** Opens the serving destination or issues time-limited access to its sandbox. */
export function VisitPage({ site, can, readiness, readinessError, onWritten, onOpenStore }: {
  site: SiteRow;
  can: PartsHeld;
  readiness: PreviewReadiness | null;
  readinessError: string;
  onWritten: () => void;
  onOpenStore: () => void;
}) {
  const writes = usePreviewWrites(onWritten);
  const opening = useRef(false);
  const [busy, setBusy] = useState(false);
  const [fallbackUrl, setFallbackUrl] = useState("");
  const [shared, setShared] = useState("");
  const productionUrl = readiness?.productionUrl || liveUrlFor(site.hostname);
  const version = readiness?.candidateRef || readiness?.bundleRef || "";
  const storefront = site.kind === "shopify_storefront";

  const canTest = can.preview && !site.systemOwned && Boolean(version) && Boolean(readiness?.testingUrl) && readiness?.canPreview === true;

  async function visitTesting(share = false) {
    if (!canTest || !readiness || opening.current) return;
    opening.current = true;
    setBusy(true);
    setFallbackUrl("");
    setShared("");
    // Reserve the tab during the click, before the cluster round trips. Detach
    // the opener while it is still blank, before navigating to the storefront.
    const tab = share ? null : window.open("about:blank", "_blank");
    if (tab) tab.opener = null;
    try {
      const preview = await writes.openPreview(site.id);
      if (!preview?.url) {
        tab?.close();
        return;
      }
      if (share) {
        setFallbackUrl(preview.url);
        const expires = new Date(preview.expiresAt).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
        try {
          await navigator.clipboard.writeText(preview.url);
          setShared("Review link copied. Access expires at " + expires + ".");
        } catch {
          setShared("Copy the review link below. Access expires at " + expires + ".");
        }
      } else if (tab && !tab.closed) {
        tab.location.replace(preview.url);
      } else {
        // A blocked or closed tab must not silently turn Testing into a visit
        // to the public site. Keep the minted link in memory for a direct click.
        setFallbackUrl(preview.url);
      }
    } finally {
      opening.current = false;
      setBusy(false);
    }
  }

  const testingState = busy ? "Opening…" : !can.preview ? "Access required" : !readiness ? "Reading" : !version ? "No version yet" : readiness.previewRefusal.code ? "Needs attention" : !storefront ? "Ready" : readiness.previewStoreId ? "Connected" : "Design preview";
  const productionState = site.status !== "live" ? "Not published" : !readiness || !storefront ? "Published" : readiness.storeId ? "Published" : "Design preview";
  return <>
    <RecordList as="ul" label="Website destinations">
      <RecordRow icon={<FlaskConical size={18} aria-hidden />} name="Sandbox" secondary={storefront ? readiness?.previewStoreDomain || "No store connected" : readiness?.testingUrl} state={testingState} tone={canTest ? "accent" : "muted"} label="Open testing website" onOpen={busy ? undefined : canTest ? () => void visitTesting() : undefined} />
      <RecordRow icon={<Globe size={18} aria-hidden />} name="Production" secondary={!storefront ? productionUrl : !readiness ? "Reading store connection…" : readiness.storeDomain || (readiness.storeId ? "Store unavailable" : "No production store connected")} state={productionState} label="Open production website" onOpen={!busy && site.status === "live" ? () => {
        window.open(productionUrl, "_blank", "noopener,noreferrer");
      } : undefined} />
    </RecordList>
    {canTest ? <Button disabled={busy} onClick={() => void visitTesting(true)}>Copy review link</Button> : null}
    {version ? <Caption>Sandbox build {shortRef(version)}</Caption> : null}
    {shared ? <p role="status">{shared}</p> : null}
    {readinessError ? <Notice tone="error" sentence="Store connections could not be read."><Button onClick={onWritten}>Try again</Button></Notice> : null}
    {readiness?.previewRefusal.code ? <Notice sentence="Testing needs attention." detail={readiness.previewRefusal.message}>{can.store ? <Button onClick={onOpenStore}>Open store settings</Button> : null}</Notice> : null}
    {writes.error ? <Notice tone="error" sentence="The testing website could not be opened." detail={writes.error} /> : null}
    {fallbackUrl ? <><Caption>Open the testing website in a new tab.</Caption><a href={fallbackUrl} target="_blank" rel="noreferrer noopener">Open testing website</a></> : null}
  </>;
}
