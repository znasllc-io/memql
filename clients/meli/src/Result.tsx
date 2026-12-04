import { useCallback, useLayoutEffect, useMemo, useRef } from "react";
import { useGeneratedScene } from "./useGeneratedScene";
import { Canvas, type CanvasView } from "./Canvas";
import type { ChoiceDeck, DeckSection } from "./choiceDeck";
import type { WorkChoice, WorkChoices } from "./workChoices";
import {
  contentOf,
  record,
  rowLabel,
  summary,
  title,
  type Content,
  type Data,
  type Part,
  type Scene,
} from "./scene";
import type { Request } from "./data";
import { groupable, groupRows, relationship } from "./relationships";
import type { Place } from "./navigation";

type ResultPlace = Extract<Place, { type: "result" }>;
type Drill = (label: string, data: unknown, path: string) => void;

function sections(
  model: Content,
  spec: Scene | null,
  place: ResultPlace,
  drill: Drill,
): DeckSection[] {
  const sections: DeckSection[] = [];
  const keys = spec?.fields ?? model.fields;
  const groupBy = spec?.layout?.groupBy;
  const parts: Part[] = spec?.parts?.length
    ? spec.parts
    : [{ type: model.many ? "records" : "summary", fields: keys }];
  function rows(
    noun: string,
    items: WorkChoice[],
    layout: WorkChoices["layout"] = "stack",
  ) {
    sections.push({
      noun,
      choices: {
        items,
        layout,
        spacing: spec?.layout?.sectionGap,
        dividers: spec?.layout?.rowDividers,
        density:
          spec?.layout?.rowDensity === "compact" ? "compact" : "comfortable",
      },
    });
  }
  for (const part of parts) {
    const fields = part.fields,
      items: WorkChoice[] = [];
    if (part.type === "diagram") {
      const graph = relationship(model, fields, groupBy);
      if (!graph) continue;
      sections.push({
        noun: graph.field
          ? "Relationships by " + title(graph.field)
          : "Relationships",
        diagram: {
          origin: graph.label || place.label,
          branches: graph.branches.map((branch) => ({
            label: branch.label,
            count: branch.records.length,
            sample: branch.samples.join(", "),
            open: () =>
              drill(branch.label, branch.records, graph.field || "related"),
          })),
        },
      });
      if (graph.branches.length > 6)
        rows("Groups", [
          {
            id: "all-groups",
            title: "Explore all " + graph.branches.length + " groups",
            action: () =>
              drill(
                "Groups",
                graph.branches.map((b) => ({
                  name: b.label,
                  count: b.records.length,
                  records: b.records,
                })),
                "groups",
              ),
          },
        ]);
    } else if (
      part.type === "records" ||
      (part.type === "summary" && model.many)
    ) {
      if (!model.many) continue;
      const groups =
        groupBy && groupable(model, groupBy)
          ? groupRows(model.rows, groupBy)
          : undefined;
      function add(row: Data, group?: string) {
        const label = fields.length
          ? rowLabel(row, fields)
          : "Record " + (items.length + 1);
        const detail = fields
          .filter((k) => summary(row[k]) !== label && k !== groupBy)
          .slice(0, 3)
          .map((k) => title(k) + " · " + summary(row[k]))
          .join("     ");
        items.push({
          id: "record/" + items.length,
          title: label,
          detail,
          group,
          action: () => drill(label, row, "record"),
        });
      }
      if (groups)
        for (const group of groups)
          for (const row of group.records) add(row, group.label);
      else for (const row of model.rows) add(row);
      const noun =
        items.length > model.rows.length
          ? "Memberships"
          : model.relation
            ? title(model.relation.field)
            : "Records";
      rows(noun, items, part.type === "summary" ? "grid" : "stack");
    } else if (part.type === "summary" && model.rows.length === 1) {
      const row = model.rows[0]!;
      if (
        fields.length === 1 &&
        fields[0] === "value" &&
        !Array.isArray(row.value) &&
        !record(row.value)
      ) {
        sections.push({ noun: "Value", text: summary(row.value) });
      } else {
        for (const k of fields)
          items.push({
            id: k,
            title: title(k),
            detail: summary(row[k]),
            action: () => drill(title(k), row[k] ?? { value: null }, k),
          });
        if (items.length) rows("Details", items);
      }
    } else if (part.type === "metrics") {
      for (const k of fields) {
        let count = 0,
          min = Infinity,
          max = -Infinity;
        for (const row of model.rows) {
          const n = row[k];
          if (typeof n !== "number" || !Number.isFinite(n)) continue;
          count++;
          min = Math.min(min, n);
          max = Math.max(max, n);
        }
        if (count) {
          const detail =
            count === 1
              ? String(min)
              : min + " – " + max + " · " + count + " values";
          items.push({
            id: k,
            title: title(k),
            detail,
            action: () =>
              drill(title(k), { minimum: min, maximum: max, count }, k),
          });
        }
      }
      if (items.length) rows("Metrics", items);
    } else if (part.type === "relations") {
      for (const k of fields) {
        const related = model.rows.flatMap((row) =>
          Array.isArray(row[k]) ? row[k] : record(row[k]) ? [row[k]] : [],
        );
        if (related.length)
          items.push({
            id: k,
            title: title(k),
            detail: related.length + " related",
            action: () => drill(title(k), related, k),
          });
      }
      if (items.length) rows("Relations", items);
    } else if (part.type === "status") {
      for (const k of fields) {
        const byStatus = new Map<string, Data[]>();
        for (const row of model.rows) {
          const name = summary(row[k]);
          const matches = byStatus.get(name);
          if (matches) matches.push(row);
          else byStatus.set(name, [row]);
        }
        for (const [name, matches] of byStatus)
          items.push({
            id: k + "/" + name,
            title: name,
            detail: title(k) + " · " + matches.length + (matches.length === 1 ? " record" : " records"),
            action: () => drill(name, matches, k),
          });
      }
      if (items.length) rows("Status", items);
    }
  }
  if (model.relation && Object.keys(model.relation.parent).length > 1) {
    const { label, parent } = model.relation;
    rows("Related information", [
      {
        id: "parent",
        title: "About " + label,
        action: () => drill(label, parent, "parent"),
      },
    ]);
  }
  return sections;
}

export function Result({
  place,
  request,
  view,
  open,
  catalogLabel,
}: {
  place: ResultPlace;
  catalogLabel?: string;
  request: Request;
  view: CanvasView;
  open: (place: Place) => void;
}) {
  const model = useMemo(() => contentOf(place.data, place.schema), [place]);
  const visual = useGeneratedScene(
    request,
    place.tool + "/" + place.path,
    place.schema,
    model,
    {
      resetOn: place,
      reportNotice: view.reportNotice,
      position: view.position,
      historyPosition: view.position,
      enabled: model.rows.length > 0,
      capabilities: {
        // A visible title can come from a record, including on a root result.
        viewLabel: catalogLabel ?? place.tool,
        deck: true,
        pagination: true,
      },
    },
  );
  const navigator = useRef(open);
  useLayoutEffect(() => {
    navigator.current = open;
  }, [open]);
  const drill: Drill = useCallback(
    (label, data, path) => {
      visual.observe("open");
      navigator.current({
        ...place,
        label,
        data,
        schema: {},
        path: place.path + "/" + path,
      });
    },
    [place, visual.observe],
  );
  const parts = useMemo(
    () => sections(model, visual.spec, place, drill),
    [model, visual.spec, place, drill],
  );
  const deck = useMemo<ChoiceDeck>(
    () => ({
      noun: "Results",
      sections: parts,
      choices: { layout: "stack", items: [] },
      sourceKey: place.tool + "/" + place.path,
      start: visual.page,
      selectStart: offset => {
        if (offset !== visual.page) visual.observe("page");
        visual.setPage(offset);
      },
      limit: visual.spec?.layout?.pageSize,
      controls: [],
    }),
    [
      parts,
      place.tool,
      place.path,
      visual.page,
      visual.setPage,
      visual.observe,
      visual.spec?.layout?.pageSize,
    ],
  );
  return (
    <Canvas
      view={{
        ...view,
        heading: place.label,
        subtitle: !model.rows.length ? "No records found." : model.many
          ? model.rows.length +
            (model.rows.length === 1 ? " record" : " records")
          : view.subtitle,
        trail: view.trail ?? title(place.app),
        deck: visual.withHistory(deck),
        ask: view.ask ? text => visual.ask(text, view.ask) : undefined,
        layoutVersions: visual.layoutVersions,
        feedbackSlots: model.rows.length ? visual.actions.length + 1 : 0,
        feedbackActions: !model.rows.length || visual.conversation || visual.progress ? [] : visual.actions,
        command: visual.command,
        message: visual.message || view.message,
      }}
    />
  );
}
