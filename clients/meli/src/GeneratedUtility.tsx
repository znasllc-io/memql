import { useMemo, useRef, useState } from "react";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import type { Request } from "./data";
import {
  categoricalField,
  groupRows,
  groupable,
  membershipKey,
  relationship,
} from "./relationships";
import {
  compose,
  contentOf,
  rowLabel,
  summary,
  title,
  type Content,
  type Data,
  type Scene,
} from "./scene";
import { useGeneratedScene } from "./useGeneratedScene";
import { choiceLayout } from "./visualFeedback";

export interface UtilityItem {
  id: string;
  data: Data;
  open?: () => void;
  selected?: boolean;
}
export interface UtilityBatch {
  title: string;
  anchor: string;
  ids: string[];
}
interface Props {
  scope: string;
  items: UtilityItem[];
  schema?: Data;
  request: Request;
  view: CanvasView;
  receiptId?: string;
  batches?: UtilityBatch[];
}
const noSchema: Data = {};

function initialChoices(model: Content): Scene | null {
  const scene = compose(model);
  if (!scene) return null;
  const detailFields = scene.fields.filter(
    (k) => !["name", "title", "label", "displayName"].includes(k),
  );
  // Simple alternatives fit together as cards. A long description benefits
  // from the full width of a row. The saved descriptor can override either.
  const stack = model.rows.some((row) =>
    detailFields.some(
      (k) => typeof row[k] === "string" && (row[k] as string).length > 80,
    ),
  );
  const group = membershipKey(model, model.fields);
  return {
    ...scene,
    parts: [{ type: stack ? "records" : "summary", fields: scene.fields }],
    ...(group && groupRows(model.rows, group).length > 1
      ? { layout: { ...scene.layout, groupBy: group } }
      : {}),
  };
}

export function GeneratedUtility({
  scope,
  items,
  schema = noSchema,
  request,
  view,
  receiptId,
  batches,
}: Props) {
  const live = useMemo(() => {
    const visible = batches && new Set(batches.flatMap((batch) => batch.ids));
    return new Map(
      items
        .filter((item) => !visible || visible.has(item.id))
        .map((item) => [item.id, item]),
    );
  }, [items, batches]);
  const latest = useRef(live);
  latest.current = live;
  const { model, ids, rows } = useMemo(() => {
    const ids = new Map<Data, string>();
    const rows = new Map<string, Data>();
    for (const item of live.values()) {
      // Duplicate display names are common. Keep the stable action identity
      // out of both the descriptor fields and the displayed projection.
      const row = { ...item.data };
      rows.set(item.id, row);
      ids.set(row, item.id);
    }
    const model = contentOf([...rows.values()], schema);
    model.proposed = initialChoices(model);
    return { model, ids, rows };
  }, [live, schema]);
  const visual = useGeneratedScene(request, "utility/" + scope, schema, model, {
    choices: true,
    enabled: live.size > 0,
  });
  const scene = visual.spec;
  const part = scene?.parts?.find(
    (p) => p.type === "records" || p.type === "summary",
  );
  const fields = part?.fields ?? scene?.fields ?? model.fields;
  const categoricalFields = fields.filter((key) =>
    categoricalField(model, key),
  );
  const constantCategories = new Set(
    categoricalFields.filter((key) => groupRows(model.rows, key).length === 1),
  );
  const group =
    scene?.layout?.groupBy ??
    categoricalFields.find((key) => !constantCategories.has(key));
  const grouped = group && groupable(model, group) ? group : undefined;
  const [focus, setFocus] = useState<{
    scope: string;
    field: string;
    value: string;
  } | null>(null);
  const diagramPart = scene?.parts?.find((p) => p.type === "diagram");
  const graph = diagramPart
    ? relationship(model, diagramPart.fields, grouped)
    : null;
  const branch =
    graph && focus?.scope === scope && graph.field === focus.field
      ? graph.branches.find((b) => b.label === focus.value)
      : undefined;
  const chosen = branch ? new Set(branch.records) : undefined;
  const entries: Entry[] = [];
  const choices = (
    batchIds: Iterable<string>,
    heading: string,
    anchor?: string,
  ) => {
    const records: Data[] = [];
    for (const id of batchIds) {
      const row = rows.get(id);
      if (row && (!chosen || chosen.has(row))) records.push(row);
    }
    if (!records.length) return;
    const ordered = grouped
      ? groupRows(records, grouped).flatMap((g) =>
          g.records.map((row) => ({ row, label: g.label })),
        )
      : records.map((row) => ({ row, label: "" }));
    entries.push({
      title: heading,
      anchor,
      gapBefore:
        entries.length && scene?.layout?.sectionGap === "wide" ? 36 : undefined,
      choices: {
        layout: choiceLayout(scene),
        spacing: scene?.layout?.sectionGap ?? "normal",
        density:
          scene?.layout?.rowDensity === "compact" ? "compact" : "comfortable",
        items: ordered.map(({ row, label }) => {
          const id = ids.get(row)!,
            item = live.get(id)!;
          const name = rowLabel(row, [
            "name",
            "title",
            "label",
            "displayName",
            ...fields,
          ]);
          const detail = fields
            .filter(
              (k) =>
                row[k] != null &&
                k !== grouped &&
                !constantCategories.has(k) &&
                summary(row[k]) !== name,
            )
            .map((k) =>
              ["description", "detail"].includes(k)
                ? summary(row[k])
                : title(k) + " · " + summary(row[k]),
            )
            .filter(Boolean)
            .join("     ");
          return {
            id,
            title: name,
            detail: detail || undefined,
            group: label || undefined,
            ...(item.selected !== undefined ? { selected: item.selected } : {}),
            ...(item.open
              ? { action: () => latest.current.get(id)?.open?.() }
              : {}),
          };
        }),
      },
    });
  };
  const diagram = graph?.field
    ? ({
        title: "By " + title(graph.field),
        diagram: {
          origin: view.heading,
          branches: graph.branches.slice(0, 6).map((b) => ({
            label: b.label,
            count: b.records.length,
            sample: b.samples.join(", "),
            open: () =>
              setFocus({ scope, field: graph.field!, value: b.label }),
          })),
        },
      } satisfies Entry)
    : null;
  if (branch)
    entries.push({ title: "All choices", action: () => setFocus(null) });
  const diagramFirst = scene?.parts?.[0]?.type === "diagram";
  if (diagram && diagramFirst) entries.push(diagram);
  if (batches) {
    for (const batch of batches) {
      const n = entries.length;
      choices(batch.ids, batch.title, batch.anchor);
      if (
        n > 0 &&
        n < entries.length &&
        entries.slice(0, n).some((e) => e.choices)
      )
        entries.splice(n, 0, { title: "", kind: "divider" });
    }
  } else choices(live.keys(), "");
  if (diagram && !diagramFirst) entries.push(diagram);
  if (visual.guidance)
    entries.unshift({ title: visual.guidance, kind: "section" });
  const command = visual.command ?? view.command;
  return (
    <Canvas
      view={{
        ...view,
        key: receiptId ? "utility/" + scope + "/" + receiptId : view.key,
        context: scene?.accent ?? view.context,
        entries: [...(view.entries ?? []), ...entries],
        feedbackActions: visual.actions.map((a) => ({
          ...a,
          disabled: a.disabled || !!view.command,
        })),
        command,
        message: visual.message || view.message,
      }}
    />
  );
}
