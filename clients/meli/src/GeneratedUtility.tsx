import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Canvas, type Action, type CanvasView, type Entry } from "./Canvas";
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
  defaultUtilityPageSize,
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
export interface UtilityPagination {
  page: number;
  selectPage: (page: number) => void;
  noun: string;
  register?: (
    step: ((direction: "next" | "previous") => boolean) | null,
  ) => void;
}
export interface UtilityControls {
  save?: Action;
  cancel?: Action;
  clearFilter?: Action;
}
interface Props {
  scope: string;
  items: UtilityItem[];
  schema?: Data;
  request: Request;
  view: CanvasView;
  receiptId?: string;
  batches?: UtilityBatch[];
  pagination?: UtilityPagination;
  controls?: UtilityControls;
}
const noSchema: Data = {};

function initialChoices(
  model: Content,
  paged: boolean,
  hasControls: boolean,
): Scene | null {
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
    layout: {
      ...scene.layout,
      rowDividers: "none",
      ...(hasControls || paged ? { actionPlacement: "below" as const } : {}),
      // A page of short names fits more choices than a page of explanations.
      ...(paged ? { pageSize: stack ? 4 : defaultUtilityPageSize } : {}),
      ...(group && groupRows(model.rows, group).length > 1
        ? { groupBy: group }
        : {}),
    },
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
  pagination,
  controls,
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
  const paged = !!pagination;
  const hasControls = !!controls;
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
    model.proposed = initialChoices(model, paged, hasControls);
    return { model, ids, rows };
  }, [live, schema, paged, hasControls]);
  const visual = useGeneratedScene(request, "utility/" + scope, schema, model, {
    choices: true,
    enabled: live.size > 0,
    capabilities: { pagination: !!pagination, controls: !!controls },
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
  const filteredIds = useMemo(
    () => [...live.keys()].filter((id) => !chosen || chosen.has(rows.get(id)!)),
    [live, chosen, rows],
  );
  const size = scene?.layout?.pageSize ?? defaultUtilityPageSize;
  const lastPage = Math.max(0, Math.ceil(filteredIds.length / size) - 1);
  const page = Math.max(0, Math.min(pagination?.page ?? 0, lastPage));
  const selectPage = pagination?.selectPage;
  const previousPage = useRef<
    { scope: string; size: number; page: number } | undefined
  >(undefined);
  useEffect(() => {
    // A saved preference may arrive after the first paint. Only compare two
    // resolved layouts. Keep a selected, previously visible option reachable
    // when regeneration puts it into a later receipt batch.
    if (!visual.ready || !selectPage) {
      previousPage.current = undefined;
      return;
    }
    const prior = previousPage.current;
    previousPage.current = { scope, size, page };
    if (!prior || prior.scope !== scope || prior.size === size) return;
    const selected = filteredIds.findIndex((id) => live.get(id)?.selected);
    const target =
      selected >= 0 && selected < (prior.page + 1) * prior.size
        ? selected
        : prior.page * prior.size;
    if (target >= (page + 1) * size)
      selectPage(Math.min(lastPage, Math.floor(target / size)));
  }, [
    scope,
    size,
    page,
    lastPage,
    filteredIds,
    live,
    selectPage,
    visual.ready,
  ]);
  const step = useCallback(
    (direction: "next" | "previous") => {
      const index = page + (direction === "next" ? 1 : -1);
      if (!selectPage || index < 0 || index > lastPage) return false;
      selectPage(index);
      return true;
    },
    [selectPage, page, lastPage],
  );
  const register = pagination?.register;
  useEffect(() => {
    register?.(step);
    return () => register?.(null);
  }, [register, step]);
  const currentControls = useRef(controls);
  currentControls.current = controls;
  const actions: Action[] = [];
  if (pagination) {
    if (page > 0)
      actions.push({
        label: "Previous " + size,
        invoke: () => step("previous"),
      });
    if (page < lastPage)
      actions.push({
        label: "Next " + Math.min(size, filteredIds.length - (page + 1) * size),
        invoke: () => step("next"),
      });
  }
  for (const key of ["clearFilter", "save", "cancel"] as const) {
    const control = controls?.[key];
    if (control)
      actions.push({
        ...control,
        ...(key === "save" ? { emphasis: "primary" as const } : {}),
        invoke: () => {
          const current = currentControls.current?.[key];
          if (current && !current.disabled) current.invoke();
        },
      });
  }
  const actionRow: Entry | undefined = actions.length
    ? { title: "", controls: { actions, label: "Work controls" } }
    : undefined;
  const above = scene?.layout?.actionPlacement === "above";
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
        dividers: scene?.layout?.rowDividers ?? "none",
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
  const pages = pagination
    ? Array.from({ length: filteredIds.length ? page + 1 : 0 }, (_, i) => {
        const start = i * size;
        const end = Math.min(start + size, filteredIds.length);
        return {
          title:
            title(pagination.noun) +
            " " +
            (start + 1) +
            "–" +
            end +
            " of " +
            filteredIds.length,
          anchor: "batch-" + i,
          ids: filteredIds.slice(start, end),
        };
      })
    : batches;
  if (pages?.length) {
    let hasChoices = false;
    for (const [i, batch] of pages.entries()) {
      const start = entries.length;
      choices(batch.ids, batch.title, batch.anchor);
      if (entries.length === start) continue;
      if (above && actionRow && i === pages.length - 1) {
        // Anchor the heading above the controls so a jump to this receipt group
        // scrolls both its actions and its first choices into view.
        const content = entries[start]!;
        content.title = "";
        content.anchor = undefined;
        entries.splice(
          start,
          0,
          { title: batch.title, anchor: batch.anchor, kind: "section" },
          actionRow,
        );
      }
      if (hasChoices) entries.splice(start, 0, { title: "", kind: "divider" });
      hasChoices = true;
    }
  } else {
    if (above && actionRow) entries.push(actionRow);
    if (!pages) choices(live.keys(), "");
  }
  if (diagram && !diagramFirst) entries.push(diagram);
  if (!above && actionRow) entries.push(actionRow);
  if (visual.guidance)
    entries.unshift({ title: visual.guidance, kind: "section" });
  const command = visual.command ?? view.command;
  return (
    <Canvas
      view={{
        ...view,
        headingLayout: "overview",
        key: receiptId ? "utility/" + scope + "/" + receiptId : view.key,
        ...(pagination && pages?.length
          ? { receipt: { anchor: "batch-" + page } }
          : {}),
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
