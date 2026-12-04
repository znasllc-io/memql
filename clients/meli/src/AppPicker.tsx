import { useEffect, useMemo, useState } from "react";
import type { CanvasView } from "./Canvas";
import { describeDraftChange, GeneratedUtility, type UtilityItem } from "./GeneratedUtility";
import type { AppDirectory, DirectoryPageStep } from "./catalog";
import type { Request } from "./data";
import type { Tool } from "./scene";

const schema = {
  type: "array",
  items: {
    type: "object",
    properties: {
      name: { type: "string" },
      description: { type: "string" },
    },
  },
};

export function AppPicker({
  workGoalId,
  view,
  apps,
  directory,
  accessKey,
  register,
  tools,
  request,
  receiptId,
  save,
  cancel,
}: {
  view: CanvasView;
  workGoalId?: string;
  apps: Map<string, string>;
  directory: AppDirectory;
  accessKey: string;
  register: (step: DirectoryPageStep | null) => void;
  tools: Tool[];
  request: Request;
  receiptId: string;
  save: (app: string) => void;
  cancel: () => void;
}) {
  const [selected, setSelected] = useState(view.position?.appSelection);
  const selectedName = selected && apps.get(selected);
  function choose(id?: string) {
    setSelected(id);
    if (view.position) view.position.appSelection = id;
  }
  useEffect(() => {
    if (selected && !apps.has(selected)) choose(undefined);
  }, [selected, apps]);
  const { counts, authorityKey } = useMemo(() => {
    const counts = new Map<string, number>();
    const authorized = tools.map((tool) => {
      counts.set(tool.app, (counts.get(tool.app) ?? 0) + 1);
      return JSON.stringify([tool.app, tool.subject, tool.kind, tool.name]);
    });
    // Kept only for this mounted canvas. A renamed app, permission change, or
    // replacement of the directory invalidates the previous animation frame.
    return {
      counts,
      authorityKey: JSON.stringify([
        accessKey,
        [...apps].sort(([a], [b]) => a.localeCompare(b)),
        authorized.sort(),
      ]),
    };
  }, [apps, tools, accessKey]);
  const items: UtilityItem[] = [];
  for (const id of directory.ids) {
    const name = apps.get(id);
    if (!name) continue;
    const count = counts.get(id);
    items.push({
      id,
      data: {
        name,
        ...(count
          ? {
              description: count + (count === 1 ? " operation" : " operations"),
            }
          : {}),
      },
      selected: selected === id,
      open: () => choose(id),
    });
  }
  return (
    <GeneratedUtility
      scope="apps"
      description="Apps available in your workspace."
      directoryGoal={workGoalId}
      workGoalId={!directory.clearFilter ? workGoalId : undefined}
      items={items}
      pagination={{
        filtered: !!directory.clearFilter,
        start: directory.start,
        limit: directory.limit,
        origin: directory.origin,
        sourceKey: directory.sourceKey,
        trail: directory.trail
          ? { ...directory.trail, authorityKey }
          : undefined,
        selectStart: directory.selectStart,
        noun: "Apps",
        register,
      }}
      controls={{
        draft: {
          changes: selectedName ? [describeDraftChange("App selection", "None", selectedName)] : [],
          close(commit) {
            if (commit && (!selected || !apps.has(selected))) return;
            choose(undefined);
            if (commit && selected) save(selected);
            else cancel();
          },
        },
        clearFilter: directory.clearFilter,
      }}
      schema={schema}
      request={request}
      receiptId={receiptId}
      view={{
        ...view,
        trail: undefined,
        subtitle: [
          selectedName
            ? selectedName + " selected"
            : items.length
              ? "Choose an app to open."
              : "",
          view.subtitle,
        ]
          .filter(Boolean)
          .join(" · "),
      }}
    />
  );
}
