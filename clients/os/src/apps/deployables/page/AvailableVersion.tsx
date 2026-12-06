import { useState } from "react";
import { GitBranch } from "lucide-react";
import { Button } from "../../../kit";
import { shortVersion, type PackageRow } from "../packages/rows";

/**
 * Inspect the available version, with or without a deployed site.
 *
 * `update` is whether a newer version waits for THIS app (`updateWaitingFor`),
 * not the source's `updateAvailable`, which answers for the whole source:
 * while a sibling app of the same deploy still waits on its candidate, the
 * source keeps the version before it, and this picker would name an update
 * this app's live site already serves.
 */
export function AvailableVersion({ pkg, update, onUpdate }: { pkg: PackageRow; update: boolean; onUpdate?: () => void }) {
  const [open, setOpen] = useState(false);
  if (pkg.sourceKind !== "repo") return null;
  return <div className="deployable-version-picker">
    <button type="button" className="deployable-piece-chip" aria-expanded={open} onClick={() => setOpen(value => !value)}>
      <GitBranch size={14} aria-hidden />Available version{update ? ` · ${shortVersion(pkg.latestKnownVersion)}` : ""}

    </button>
    {open ?
      <div className="deployable-version-row"><span>Upstream</span><div><strong className="os-mono">{shortVersion(pkg.latestKnownVersion) || "Not checked yet"}</strong><small>{update ? pkg.autoDeploy ? "Automatic deployment is enabled" : "Ready when you choose to deploy" : "No newer version detected"}</small></div>{update && onUpdate ? <Button onClick={onUpdate}>Review update</Button> : null}</div>
     : null}
  </div>;
}
