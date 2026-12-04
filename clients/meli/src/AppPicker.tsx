import { useEffect, useState } from "react";
import type { CanvasView } from "./Canvas";
import {
  GeneratedUtility,
  type UtilityBatch,
  type UtilityItem,
} from "./GeneratedUtility";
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
  view,
  apps,
  batches,
  tools,
  request,
  receiptId,
  save,
  cancel,
}: {
  view: CanvasView;
  apps: Map<string, string>;
  batches: UtilityBatch[];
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
  const counts = new Map<string, number>();
  for (const tool of tools)
    counts.set(tool.app, (counts.get(tool.app) ?? 0) + 1);
  const items: UtilityItem[] = [];
  for (const batch of batches) {
    for (const id of batch.ids) {
      const name = apps.get(id);
      if (!name) continue;
      const count = counts.get(id);
      items.push({
        id,
        data: {
          name,
          ...(count
            ? {
                description:
                  count + (count === 1 ? " operation" : " operations"),
              }
            : {}),
        },
        selected: selected === id,
        open: () => choose(id),
      });
    }
  }
  return (
    <GeneratedUtility
      scope="apps"
      items={items}
      batches={batches}
      schema={schema}
      request={request}
      receiptId={receiptId}
      view={{
        ...view,
        back: undefined,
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
        actions: [
          {
            label: "Save",
            disabled: !selectedName,
            invoke: () => {
              if (selected && apps.has(selected)) save(selected);
            },
          },
          {
            label: "Cancel",
            invoke: () => {
              choose(undefined);
              cancel();
            },
          },
          ...(view.actions ?? []),
        ],
      }}
    />
  );
}
