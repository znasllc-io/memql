import { useMemo } from "react";
import { useGeneratedScene } from "./useGeneratedScene";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import { collectionHeading } from "./collectionHeading";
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
const PAGE = 20;
type Drill = (label: string, data: unknown, path: string) => void;
function sections(
  model: Content,
  spec: Scene | null,
  place: ResultPlace,
  page: number,
  setPage: (p: number) => void,
  drill: Drill,
): Entry[] {
  const entries: Entry[] = [],
    keys = spec?.fields ?? model.fields,
    groupBy = spec?.layout?.groupBy,
    compact = spec?.layout?.rowDensity === "compact";
  const parts: Part[] = spec?.parts?.length
    ? spec.parts
    : [{ type: model.many ? "records" : "summary", fields: keys }];
  const gap = spec?.layout?.sectionGap === "wide" ? 62 : 35;
  const property = (row: Data, k: string): Entry => ({
    title: title(k),
    detail: summary(row[k]),
    ...(record(row[k]) || Array.isArray(row[k])
      ? { action: () => drill(title(k), row[k], k) }
      : {}),
  });
  for (const part of parts) {
    const start = entries.length,
      fields = part.fields;
    if (part.type === "diagram") {
      const graph = relationship(model, fields, groupBy);
      if (!graph) continue;
      // Slice before drawing. The record list and its pages keep every member
      // reachable even when the number of branches exceeds the visual budget.
      const branches = graph.branches.slice(0, 6);
      entries.push(
        {
          title: graph.field
            ? "Relationships · " + title(graph.field)
            : "Relationships",
          kind: "section",
        },
        {
          title: "Relationship diagram",
          diagram: {
            origin: graph.label || place.label,
            branches: branches.map((b) => ({
              label: b.label,
              count: b.records.length,
              sample: b.samples.join(", "),
              open: () => drill(b.label, b.records, graph.field || "related"),
            })),
          },
        },
      );
      if (graph.branches.length > branches.length)
        entries.push({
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
        });
    } else if (
      part.type === "records" ||
      (part.type === "summary" && model.many)
    ) {
      if (!model.many) continue;
      const groups =
        groupBy && groupable(model, groupBy)
          ? groupRows(model.rows, groupBy)
          : undefined;
      const flat = groups
        ? groups.flatMap((group) =>
            group.records.map((row) => ({ row, group: group.label })),
          )
        : model.rows.map((row) => ({ row, group: "" }));
      const pages = Math.max(1, Math.ceil(flat.length / PAGE)),
        current = Math.min(page, pages - 1),
        slice = flat.slice(current * PAGE, (current + 1) * PAGE);
      const noun =
        flat.length > model.rows.length
          ? "Memberships"
          : model.relation
            ? title(model.relation.field)
            : "Records";
      const heading = collectionHeading(
        noun,
        false,
        current * PAGE,
        current * PAGE + slice.length,
        flat.length,
      );
      entries.push({
        title: heading.announcement,
        collectionHeading: heading,
        kind: "section",
      });
      let lastGroup: string | undefined;
      for (const [i, { group, row }] of slice.entries()) {
        if (group && group !== lastGroup) {
          entries.push({
            title: group,
            kind: "group",
            gapBefore:
              lastGroup === undefined
                ? 8
                : spec?.layout?.sectionGap === "wide"
                  ? 30
                  : 20,
          });
          lastGroup = group;
        }
        const label = rowLabel(row, fields);
        const detail = fields
          .filter((k) => summary(row[k]) !== label && k !== groupBy)
          .slice(0, 3)
          .map((k) => title(k) + " · " + summary(row[k]))
          .join("     ");
        entries.push({
          title: fields.length ? label : "Record " + (current * PAGE + i + 1),
          detail,
          compact,
          dividerAfter:
            spec?.layout?.rowDividers === "line" &&
            i + 1 < slice.length &&
            slice[i + 1]!.group === group,
          inset: group ? 14 : 0,
          gapBefore: spec?.layout?.sectionGap === "wide" && !compact ? 8 : 0,
          action: () => drill(label, row, "record"),
        });
      }
      if (pages > 1) {
        if (current > 0)
          entries.push({
            title: "Previous records",
            action: () => setPage(current - 1),
          });
        if (current + 1 < pages)
          entries.push({
            title: "Next records",
            action: () => setPage(current + 1),
          });
      }
    } else if (part.type === "summary" && model.rows.length === 1) {
      entries.push(...fields.map((k) => property(model.rows[0]!, k)));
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
        if (count)
          entries.push({
            title: title(k),
            detail:
              count === 1
                ? String(min)
                : min + " – " + max + " · " + count + " values",
          });
      }
    } else if (part.type === "relations") {
      for (const k of fields) {
        const related = model.rows.flatMap((row) =>
          Array.isArray(row[k]) ? row[k] : record(row[k]) ? [row[k]] : [],
        );
        if (related.length)
          entries.push({
            title: title(k),
            detail: related.length + " related",
            action: () => drill(title(k), related, k),
          });
      }
    } else if (part.type === "status") {
      for (const k of fields) {
        const counts = new Map<string, number>();
        for (const row of model.rows) {
          const name = summary(row[k]);
          counts.set(name, (counts.get(name) ?? 0) + 1);
        }
        for (const [name, count] of counts)
          entries.push({
            title: title(k) + " · " + name,
            detail: String(count),
          });
      }
    }
    if (start > 0 && entries[start]) entries[start]!.gapBefore = gap;
  }
  if (model.relation && Object.keys(model.relation.parent).length > 1) {
    const { label, parent } = model.relation;
    entries.push({
      title: "About " + label,
      action: () => drill(label, parent, "parent"),
    });
  }
  return entries;
}

export function Result({
  place,
  request,
  view,
  open,
}: {
  place: ResultPlace;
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
    { resetOn: place },
  );
  const { page, setPage, spec } = visual;
  const drill: Drill = (label, data, path) =>
    open({ ...place, label, data, schema: {}, path: place.path + "/" + path });
  const entries = sections(model, spec, place, page, setPage, drill);
  if (visual.guidance)
    entries.unshift({ title: visual.guidance, kind: "section" });
  return (
    <Canvas
      view={{
        ...view,
        key: view.key + "/records/" + page,
        heading: place.label,
        trail: view.trail ?? title(place.app),
        subtitle: model.many
          ? model.rows.length +
            (model.rows.length === 1 ? " record" : " records")
          : undefined,
        entries,
        feedbackActions: visual.actions,
        command: visual.command,
        message: visual.message || view.message,
      }}
    />
  );
}
