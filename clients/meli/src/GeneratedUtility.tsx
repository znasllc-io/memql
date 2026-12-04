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
  maxUtilityPageSize,
  contentOf,
  rowLabel,
  sceneKey,
  summary,
  title,
  type Content,
  type Data,
  type Scene,
} from "./scene";
import { useGeneratedScene, type EditorDraft } from "./useGeneratedScene";
import { choiceLayout, choicePart } from "./visualFeedback";
import type { DirectoryPageStep, PageRequest } from "./catalog";
import type { WorkChoice, WorkChoices } from "./workChoices";
import { hasDistinctChoiceIcons, maxSegments } from "./segmentedChoices";
import { collectionHeading, collectionSectionGap } from "./collectionHeading";
import type { ChoiceDeck, DeckAnchor } from "./choiceDeck";

export function fieldSubtitle(value?: string, required?: boolean, description?: string) {
  return [value || "Set value", required && "Required", description].filter(Boolean).join(" · ");
}

export function describeDraftChange(label: string, saved: string, proposed: string) {
  return `${label} would change from ${saved} to ${proposed}.`;
}

export interface UtilityItem {
  id: string;
  data: Data;
  /** Keep live input values and required state outside generated scene data. */
  field?: { value?: string; required?: boolean };
  open?: (origin?: DeckAnchor) => void;
  selected?: boolean;
  icon?: WorkChoice["icon"];
}
export interface UtilityBatch {
  title: string;
  anchor: string;
  ids: string[];
}
export interface UtilityPagination extends PageRequest {
  filtered?: boolean;
  trail?: ChoiceDeck["trail"];
  start: number;
  sourceKey?: string;
  selectStart: (start: number, request?: PageRequest) => void;
  noun: string;
  viewLabel?: string;
  register?: (step: DirectoryPageStep | null) => void;
}
export interface UtilityControls {
  draft?: EditorDraft;
  save?: Action;
  cancel?: Action;
  clearFilter?: Action;
}
interface Props {
  workGoalId?: string;
  directoryGoal?: string;
  scope: string;
  items: UtilityItem[];
  description?: string | ((items: readonly UtilityItem[]) => string | undefined);
  schema?: Data;
  request: Request;
  view: CanvasView;
  receiptId?: string;
  batches?: UtilityBatch[];
  pagination?: UtilityPagination;
  sectionField?: string;
  /** The selected items in this utility represent one exclusive setting. */
  exclusiveGroup?: string;
  controls?: UtilityControls;
}
const noSchema: Data = {};

function initialChoices(
  model: Content,
  paged: boolean,
  hasControls: boolean,
  segmented: boolean,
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
    parts: [
      {
        type: segmented ? "segmented" : stack ? "records" : "summary",
        fields: scene.fields,
      },
    ],
    layout: {
      ...scene.layout,
      rowDividers: "none",
      ...(hasControls || paged ? { actionPlacement: "below" as const } : {}),
      ...(group && groupRows(model.rows, group).length > 1
        ? { groupBy: group }
        : {}),
    },
  };
}

export function GeneratedUtility({
  workGoalId,
  directoryGoal,
  scope,
  items,
  description,
  schema = noSchema,
  request,
  view,
  receiptId,
  batches,
  pagination: directory,
  sectionField,
  exclusiveGroup,
  controls,
}: Props) {
  // Standalone generated choices always use the fitted canvas. A directory
  // can provide its own cursor when searches and history share that position.
  const windowKey = JSON.stringify([scope, receiptId ?? view.key]);
  const [localWindow, setLocalWindow] = useState<
    PageRequest & { key: string; start: number }
  >();
  const selectLocalStart = useCallback(
    (start: number, request?: PageRequest) => {
      setLocalWindow((prior) => ({
        ...(request ?? (prior?.key === windowKey ? prior : {})),
        key: windowKey,
        start,
      }));
    },
    [windowKey],
  );
  const pagination: UtilityPagination | undefined =
    directory ??
    (batches
      ? undefined
      : {
          ...(localWindow?.key === windowKey ? localWindow : { start: 0 }),
          noun: view.heading || title(scope),
          sourceKey: windowKey,
          selectStart: selectLocalStart,
        });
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
  const draft = controls?.draft;
  const dirty = !!draft?.changes.length;
  const options = items.filter(item => item.selected !== undefined);
  const supportsSegments = !!exclusiveGroup && options.length <= maxSegments;
  const segmented = supportsSegments && options.length >= 2;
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
    model.segmented = supportsSegments;
    model.proposed = initialChoices(model, paged, hasControls, segmented);
    return { model, ids, rows };
  }, [live, schema, paged, hasControls, supportsSegments, segmented]);
  const viewScope = "utility/" + scope;
  const authorityKey = pagination?.trail?.authorityKey;
  const visual = useGeneratedScene(
    request,
    paged ? viewScope + "/deck" : viewScope,
    schema,
    model,
    {
      choices: true,
      discardReview: dirty ? draft : undefined,
      workGoalId,
      directory: directoryGoal && (scope === "settings" || scope === "apps") ? { goal: directoryGoal, surface: scope } : undefined,
      enabled: live.size > 0,
      capabilities: {
        pagination: paged,
        deck: paged,
        controls: hasControls,
        segmented,
        selectable: options.length > 0,
        choiceIcons: items.some(item => !!item.icon),
        iconOnlySegments: segmented && hasDistinctChoiceIcons(options),
        viewLabel: pagination?.viewLabel ?? pagination?.noun ?? scope,
      },
      historyOwner:
        pagination?.trail?.groups[pagination.trail.active]?.id ??
        (pagination?.sourceKey || "original"),
      authorityKey: JSON.stringify([windowKey, authorityKey]),
      rememberSearch: !!pagination?.trail,
      historyPosition: pagination?.trail ? view.position : undefined,
      searchTurn: pagination?.trail?.transition?.serial,
      reportNotice: view.reportNotice,
      start: pagination?.start,
      previousDeckScope: paged ? viewScope : undefined,
    },
  );
  const resolvedScene = useRef<
    | {
        scope: string;
        request: Request;
        schema: Data;
        authority?: string;
        scene: Scene | null;
      }
    | undefined
  >(undefined);
  if (paged && live.size && visual.ready) {
    resolvedScene.current = {
      scope,
      request,
      schema,
      authority: authorityKey,
      scene: visual.cached,
    };
  }
  const resolved = resolvedScene.current;
  // An empty search pauses preference reads. Keep the shared layout while its
  // choice set is empty and while returning to a nonempty search.
  const scene =
    paged &&
    resolved?.scope === scope &&
    resolved.request === request &&
    resolved.schema === schema &&
    resolved.authority === authorityKey
      ? live.size && visual.ready
        ? visual.spec
        : resolved.scene
      : visual.spec;
  const fitKey = useMemo(
    () => (paged && scene ? sceneKey(scene) : undefined),
    [paged, scene],
  );
  const part = choicePart(scene);
  const fields = part?.fields ?? scene?.fields ?? model.fields;
  const categoricalFields = fields.filter((key) =>
    categoricalField(model, key),
  );
  const constantCategories = new Set(
    categoricalFields.filter((key) => groupRows(model.rows, key).length === 1),
  );
  const group =
    scene?.layout?.groupBy ??
    sectionField ??
    categoricalFields.find((key) => !constantCategories.has(key));
  const grouped = group && groupable(model, group) ? group : undefined;
  const [focus, setFocus] = useState<{
    scope: string;
    field: string;
    value: string;
  } | null>(null);
  const diagramPart = scene?.parts?.find((p) => p.type === "diagram");
  const graph = diagramPart
    ? relationship(model, diagramPart.fields, grouped, sectionField)
    : null;
  const branch =
    graph && focus?.scope === scope && graph.field === focus.field
      ? graph.branches.find((b) => b.label === focus.value)
      : undefined;
  const [exploreScope, setExploreScope] = useState<string | null>(null);
  const explore = paged && !!graph?.field && exploreScope === scope;
  const sourceKey = JSON.stringify([
    scope,
    pagination?.sourceKey ?? "",
    explore,
    branch?.label ?? "",
  ]);
  const chosen = branch ? new Set(branch.records) : undefined;
  const filteredIds = useMemo(
    () => [...live.keys()].filter((id) => !chosen || chosen.has(rows.get(id)!)),
    [live, chosen, rows],
  );
  const collectionDescription = !filteredIds.length ? undefined
    : typeof description === "function" ? description(filteredIds.map(id => live.get(id)!)) : description;
  type Measured = {
    source: string;
    authority?: string;
    size?: number;
    starts: number[];
    active: number;
  };
  const pages = useRef<Measured | undefined>(undefined);
  const beforeResize = useRef<Measured | undefined>(undefined);
  const savedSize = scene?.layout?.pageSize;
  const onPages = useCallback(
    (starts: number[], active: number) => {
      const previous = pages.current;
      if (
        previous?.source === sourceKey &&
        previous.authority === authorityKey &&
        previous.size !== savedSize
      )
        beforeResize.current = previous;
      pages.current = {
        source: sourceKey,
        authority: authorityKey,
        size: savedSize,
        starts,
        active,
      };
    },
    [sourceKey, authorityKey, savedSize],
  );
  const renderedChoices = useRef<WorkChoices | undefined>(undefined);
  const step: DirectoryPageStep = useCallback(
    (direction, count) => {
      if (!pagination) return false;
      const measured = pages.current;
      if (measured?.source !== sourceKey || measured.authority !== authorityKey)
        return false;
      const { starts, active } = measured;
      const from = starts[active];
      if (from === undefined) return false;
      const limit =
        count === undefined
          ? undefined
          : Math.min(maxUtilityPageSize, Math.max(1, Math.floor(count)));
      if (direction === "show") {
        if (!limit) return false;
        visual.observe("page");
        pagination.selectStart(from, { limit, origin: from });
        return true;
      }
      const next = starts[active + (direction === "next" ? 1 : -1)];
      if (next === undefined) return false;
      visual.observe("page");
      if (
        limit === undefined ||
        limit === (pagination.limit ?? scene?.layout?.pageSize)
      ) {
        pagination.selectStart(next);
      } else if (direction === "next") {
        // The last visible item stays behind the new boundary even when the
        // requested count no longer divides the page the user just saw.
        pagination.selectStart(next, { limit, origin: next });
      } else {
        pagination.selectStart(from - 1, { limit, origin: from });
      }
      return true;
    },
    [pagination, sourceKey, authorityKey, scene?.layout?.pageSize, visual.observe],
  );
  const register = pagination?.register;
  useEffect(() => {
    register?.(step);
    return () => register?.(null);
  }, [register, step]);
  const resolvedLimit = useRef<
    { scope: string; size: number | undefined } | undefined
  >(undefined);
  const selectStart = pagination?.selectStart;
  useEffect(() => {
    if (!visual.ready || !selectStart) {
      resolvedLimit.current = undefined;
      return;
    }
    const prior = resolvedLimit.current;
    const size = scene?.layout?.pageSize;
    resolvedLimit.current = { scope, size };
    if (prior?.scope !== scope || prior.size === size) return;
    // Canvas can deliver the new fit before this effect runs. Use the old
    // display bounds when deciding whether the selected card should stay here.
    const measured =
      pages.current?.size === prior.size ? pages.current : beforeResize.current;
    const previous =
      measured?.source === sourceKey && measured.authority === authorityKey
        ? measured
        : undefined;
    const from = previous?.starts[previous.active] ?? pagination?.start ?? 0;
    const end =
      previous?.starts[previous.active + 1] ??
      renderedChoices.current?.items.length ??
      0;
    const selected =
      renderedChoices.current?.items.findIndex((item) => item.selected) ?? -1;
    const anchor =
      previous && selected >= from && selected < end ? selected : from;
    selectStart(anchor, {});
  }, [
    visual.ready,
    scope,
    scene?.layout?.pageSize,
    selectStart,
    sourceKey,
    authorityKey,
    pagination?.start,
  ]);
  const footerControls: UtilityControls | undefined = draft ? {
    clearFilter: controls?.clearFilter,
    cancel: { label: dirty ? "Cancel" : "Back", invoke: dirty ? visual.requestDiscard : () => draft.close(false) },
    save: { label: "Save", disabled: !dirty, invoke: () => draft.close(true) },
  } : controls;
  const currentControls = useRef(footerControls);
  currentControls.current = footerControls;
  const actions: Action[] = [];
  const footerOrder = [
    ["clearFilter", controls?.clearFilter?.emphasis],
    ["cancel", "secondary"],
    ["save", "primary"],
  ] as const;
  for (const [key, emphasis] of footerOrder) {
    const control = footerControls?.[key];
    if (control)
      actions.push({
        ...control,
        emphasis,
        invoke: () => {
          const current = currentControls.current?.[key];
          if (current && current.label === control.label && !current.disabled) {
            if (key === "clearFilter") visual.observe("filter");
            current.invoke();
          }
        },
      });
  }
  const actionRow: Entry | undefined = actions.length
    ? { title: "", controls: { actions, label: "Work controls" } }
    : undefined;
  const above = scene?.layout?.actionPlacement === "above";
  const entries: Entry[] = [];
  const buildChoices = (batchIds: Iterable<string>): WorkChoices => {
    const records: Data[] = [];
    for (const id of batchIds) {
      const row = rows.get(id);
      if (row && (!chosen || chosen.has(row))) records.push(row);
    }
    const ordered = grouped
      ? groupRows(records, grouped, grouped === sectionField).flatMap((g) =>
          g.records.map((row) => ({ row, label: g.label })),
        )
      : records.map((row) => ({ row, label: "" }));
    return {
      layout:
        part?.type === "segmented" && !segmented
          ? "stack"
          : choiceLayout(scene),
      dividers: scene?.layout?.rowDividers ?? "none",
      selectionIndicator: scene?.layout?.selectionIndicator,
      choiceIcons: scene?.layout?.choiceIcons,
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
              !(item.field && k === "description") &&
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
          detail: item.field
            ? fieldSubtitle(item.field.value, item.field.required,
                [row.description, detail].filter(Boolean).join(" · "))
            : part?.type === "segmented" && typeof row.description === "string"
              ? row.description
              : detail || undefined,
          ...(item.icon ? { icon: item.icon } : {}),
          ...(part?.type === "segmented" && item.selected !== undefined
            ? { exclusiveGroup }
            : {}),
          group: label || undefined,
          ...(item.selected !== undefined ? { selected: item.selected } : {}),
          ...(item.open
            ? { action: () => {
                const current = latest.current.get(id);
                if (!current?.open) return;
                visual.observe(current.selected === undefined ? "open" : "select");
                current.open({ group: visual.groupId,
                  start: pages.current?.starts[pages.current.active] ?? pagination?.start });
              } }
            : {}),
        };
      }),
    };
  };
  const choices = (ids: Iterable<string>, heading: string, anchor?: string) => {
    const options = buildChoices(ids);
    if (!options.items.length) return;
    entries.push({
      title: heading,
      anchor,
      gapBefore:
        entries.length && scene?.layout?.sectionGap === "wide" ? 36 : undefined,
      choices: options,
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
  const deckChoices = pagination ? buildChoices(filteredIds) : undefined;
  if (pagination && deckChoices && graph?.field) {
    if (explore) {
      deckChoices.items = graph.branches.map((b) => ({
        id: "group:" + b.label,
        title: b.label,
        detail: b.records.length + " choices",
        action: () => {
          setFocus({ scope, field: graph.field!, value: b.label });
          setExploreScope(null);
          pagination.selectStart(0, { limit: pagination.limit });
        },
      }));
      actions.unshift({
        label: "All choices",
        invoke: () => {
          setFocus(null);
          setExploreScope(null);
          pagination.selectStart(0, { limit: pagination.limit });
        },
      });
    } else {
      actions.unshift({
        label: branch ? "All choices" : "Explore groups",
        invoke: () => {
          if (branch) setFocus(null);
          else setExploreScope(scope);
          pagination.selectStart(0, { limit: pagination.limit });
        },
      });
    }
  }
  renderedChoices.current = deckChoices;
  let deck: ChoiceDeck | undefined =
    pagination && deckChoices
      ? {
          noun: explore ? "Groups" : pagination.noun,
          description: collectionDescription,
          filtered: pagination.filtered,
          choices: deckChoices,
          trail: pagination.trail,
          controls: actions,
          start: pagination.start,
          origin: pagination.origin,
          limit: pagination.limit ?? scene?.layout?.pageSize,
          sourceKey,
          fitKey,
          selectStart: (offset: number, options?: PageRequest) => {
            if (offset !== pagination.start || options) visual.observe("page");
            pagination.selectStart(offset, options);
          },
          onPages,
          progressTotal: deckChoices.items.length,
        }
      : undefined;
  if (!deck && batches?.length) {
    let hasChoices = false;
    for (const [i, batch] of batches.entries()) {
      const start = entries.length;
      choices(batch.ids, batch.title, batch.anchor);
      if (entries.length === start) continue;
      if (above && actionRow && i === batches.length - 1) {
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
  } else if (!deck) {
    if (above && actionRow) entries.push(actionRow);
    if (!batches) choices(live.keys(), "");
  }
  if (!deck && diagram && !diagramFirst) entries.push(diagram);
  if (!deck && !above && actionRow) {
    // In-flow receipt actions can use the full section gap as the receipt scrolls.
    if (entries.length) actionRow.gapBefore = collectionSectionGap();
    entries.push(actionRow);
  }
  if (!deck && batches && visual.hasRevisions) {
    // Older receipts start out anchored to batch entries. Once they gain a
    // layout revision, keep each batch and diagram reachable on the dot rail.
    const sections: NonNullable<ChoiceDeck["sections"]> = [];
    let noun = view.heading;
    for (const entry of entries) {
      if (entry.kind === "section" && entry.title) noun = entry.title;
      if (entry.choices)
        sections.push({ noun: entry.title || noun, choices: entry.choices });
      if (entry.diagram)
        sections.push({ noun: entry.title || noun, diagram: entry.diagram });
    }
    deck = {
      noun: view.heading,
      description: collectionDescription,
      choices: { layout: "stack", items: [] },
      sections,
      controls: [
        ...(branch
          ? [{ label: "All choices", invoke: () => setFocus(null) }]
          : []),
        ...actions,
      ],
      start: visual.page,
      selectStart: visual.setPage,
      progressTotal: filteredIds.length,
    };
  }
  const localCommand = view.command;
  const command = visual.command ?? (localCommand?.purpose === "filter" ? {
    ...localCommand, submit: (value: string) => {
      if (value.trim()) visual.observe(localCommand.label === "Search" ? "search" : "filter");
      return localCommand.submit(value);
    },
  } : localCommand);
  return (
    <Canvas
      view={{
        ...view,
        key: receiptId ? "utility/" + scope + "/" + receiptId : view.key,
        ...(deck
          ? { deck: visual.withHistory(deck), receipt: undefined, entries: [] }
          : {
              entries: [...(view.entries ?? []), ...entries],
              feedbackHeading: collectionHeading(
                view.heading || title(scope), false, 0, filteredIds.length, filteredIds.length,
              ),
            }),
        ask: view.ask ? text => visual.ask(text, view.ask) : undefined,
        layoutVersions: visual.layoutVersions,
        feedbackActions: visual.conversation || visual.progress
          ? []
          : visual.actions.map((a) => ({
              ...a,
              disabled: a.disabled || !!view.command,
            })),
        command,
        message: visual.message || view.message,
      }}
    />
  );
}
