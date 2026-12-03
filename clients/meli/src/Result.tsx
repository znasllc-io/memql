import { problem, type MeliMessage } from "./problems";
import { useEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import {
  compose,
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
import { fetchScene, type Request } from "./data";
import { groupable, groupRows, relationship } from "./relationships";
import {
  feedbackName,
  revise,
  sceneEquals,
  type FeedbackAction,
} from "./visualFeedback";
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
      entries.push({
        title:
          (model.relation ? title(model.relation.field) : "Records") +
          " · " +
          model.rows.length,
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
          inset: group ? 14 : 0,
          gapBefore: spec?.layout?.sectionGap === "wide" && !compact ? 8 : 0,
          action: () => drill(label, row, "record"),
        });
      }
      if (pages > 1) {
        entries.push({
          title:
            "Records " +
            (current * PAGE + 1) +
            "–" +
            Math.min(flat.length, (current + 1) * PAGE) +
            " of " +
            flat.length,
          kind: "section",
        });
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
  const initial = useMemo(() => compose(model, [], model.proposed), [model]);
  const [spec, show] = useState(initial),
    [saved, save] = useState<{ key: string; rejected: Scene[] } | null>(null);
  const [page, setPage] = useState(0),
    [note, notify] = useState<MeliMessage>(""),
    [failure, explain] = useState<MeliMessage>(""),
    [busy, lock] = useState(false);
  const [command, edit] = useState<{
    action: FeedbackAction;
    id: number;
  } | null>(null);
  const token = useRef(0),
    pending = useRef<AbortController | null>(null);
  useEffect(() => {
    const ctrl = new AbortController();
    show(initial);
    save(null);
    setPage(0);
    notify("");
    explain("");
    edit(null);
    lock(false);
    fetchScene(
      request,
      place.tool + "/" + place.path,
      place.schema,
      model,
      ctrl.signal,
    )
      .then((result) => {
        if (!ctrl.signal.aborted) {
          show(result.spec);
          save(result);
        }
      })
      .catch((e) => {
        if (!ctrl.signal.aborted)
          notify(problem(e, "Meli couldn’t load your visual preferences."));
      });
    return () => {
      ctrl.abort();
      pending.current?.abort();
      pending.current = null;
    };
  }, [request, model, place, initial]);
  function begin(action: FeedbackAction) {
    if (!spec || !saved || pending.current) return;
    flushSync(() => {
      explain("");
      notify("");
      edit({ id: ++token.current, action });
    });
  }
  function closeCommand() {
    if (!command) return;
    const label = feedbackName[command.action] + " visual";
    edit(null);
    explain("");
    requestAnimationFrame(() => {
      if (document.querySelector("input[data-command]")) return;
      document
        .querySelector<HTMLButtonElement>('button[aria-label="' + label + '"]')
        ?.focus({ preventScroll: true });
    });
  }
  async function submit(noteText: string) {
    if (!command || !spec || !saved || pending.current) return;
    const { action } = command,
      revision = revise(action, noteText, spec, model, saved.rejected);
    if (revision.problem) {
      explain(revision.problem);
      return;
    }
    if (action === "regenerate" && !revision.replacement) {
      explain(
        "Every available layout has been tried. Add a grouping or spacing instruction to choose a different layout.",
      );
      return;
    }
    const ctrl = new AbortController();
    pending.current = ctrl;
    lock(true);
    explain("");
    try {
      await request(
        "/meli/scenes/" + saved.key + "/feedback",
        "POST",
        {
          scene: spec,
          action,
          ...(revision.replacement
            ? { replacement: revision.replacement }
            : {}),
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      const rejected =
        action === "dislike"
          ? [...saved.rejected, spec]
          : action === "like"
            ? saved.rejected.filter((s) => !sceneEquals(s, spec))
            : saved.rejected;
      save({ ...saved, rejected });
      show(revision.replacement ?? (action === "dislike" ? null : spec));
      setPage(0);
      closeCommand();
      notify(
        action === "like"
          ? "Visual preference saved."
          : action === "dislike"
            ? "Dislike saved."
            : "New layout saved.",
      );
    } catch (e) {
      if (!ctrl.signal.aborted)
        explain(problem(e, "Meli couldn’t save your visual preference."));
    } finally {
      if (pending.current === ctrl) {
        pending.current = null;
        lock(false);
      }
    }
  }
  const drill: Drill = (label, data, path) =>
    open({ ...place, label, data, schema: {}, path: place.path + "/" + path });
  const entries = sections(model, spec, place, page, setPage, drill);
  if (typeof failure === "string" && failure)
    entries.unshift({ title: failure, kind: "section" });
  return (
    <Canvas
      view={{
        ...view,
        key: view.key + "/records/" + page,
        context: spec?.accent,
        heading: place.label,
        trail: view.trail ?? title(place.app),
        subtitle: model.many ? model.rows.length + " records" : undefined,
        entries,
        actions: (["like", "dislike", "regenerate"] as const).map((action) => ({
          label: feedbackName[action] + " visual",
          disabled: !saved || !spec || busy,
          invoke: () => begin(action),
        })),
        command: command
          ? {
              id: command.id,
              label: feedbackName[command.action],
              busy,
              submit: (text) => void submit(text),
              cancel: closeCommand,
            }
          : undefined,
        message: failure || note || view.message,
      }}
    />
  );
}
