import { useEffect, useMemo, useState } from "react";
import { Canvas, type CanvasView, type Entry } from "./Canvas";
import {
  checkedScene,
  compose,
  contentOf,
  fieldsOf,
  record,
  rowLabel,
  summary,
  title,
  type Data,
  type Scene,
} from "./scene";
import { fetchScene, type Request } from "./data";
import type { Place } from "./navigation";

type ResultPlace = Extract<Place, { type: "result" }>;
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
  const [spec, setSpec] = useState(initial),
    [saved, save] = useState<{ key: string; rejected: Scene[] } | null>(null),
    [note, notify] = useState(""),
    [busy, setBusy] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    let active = true;
    setSpec(initial);
    save(null);
    notify("");
    setBusy(false);
    fetchScene(
      request,
      place.tool + "/" + place.path,
      place.schema,
      model,
      controller.signal,
    )
      .then((s) => {
        if (active) {
          setSpec(s.spec);
          save(s);
        }
      })
      .catch((e) => {
        if (active)
          notify(
            "Visual preferences unavailable · " +
              String(e instanceof Error ? e.message : e),
          );
      });
    return () => {
      active = false;
      controller.abort();
    };
  }, [request, model, place, initial]);
  async function rate(liked: boolean) {
    if (!saved || !spec || busy) return;
    setBusy(true);
    const path = "/contour/scenes/" + saved.key;
    try {
      const result = await request(path + "/feedback", "POST", {
        scene: spec,
        liked,
      });
      const rejected =
        record(result) && Array.isArray(result.rejected)
          ? result.rejected.flatMap((s) => checkedScene(s, model.fields) ?? [])
          : saved.rejected;
      if (liked) notify("Saved this visual for future results.");
      else {
        const next = compose(model, [...rejected, spec]);
        const stored = next
          ? await request(path, "PUT", { scene: next })
          : null;
        setSpec(
          (record(stored) && checkedScene(stored.scene, model.fields)) || next,
        );
        notify(
          next
            ? "Showing a regenerated visual."
            : "Showing the underlying records.",
        );
      }
      save({
        key: saved.key,
        rejected: liked ? rejected : [...rejected, spec],
      });
    } catch (e) {
      notify(String(e instanceof Error ? e.message : e));
    } finally {
      setBusy(false);
    }
  }
  const entries: Entry[] = [];
  function drill(label: string, data: unknown, path: string) {
    open({ ...place, label, data, schema: {}, path: place.path + "/" + path });
  }
  const property = (row: Data, k: string): Entry => ({
    title: title(k),
    detail: summary(row[k]),
    ...(record(row[k]) || Array.isArray(row[k])
      ? { action: () => drill(title(k), row[k], k) }
      : {}),
  });
  const parts = spec?.parts?.length
    ? spec.parts
    : [
        {
          type: model.many ? "records" : "summary",
          fields: spec?.fields ?? model.fields,
        },
      ];
  for (const part of parts) {
    const keys = part.fields;
    if (part.type === "records" || (model.many && part.type === "summary")) {
      model.rows.forEach((row, i) => {
        const label = rowLabel(row, keys),
          ds = keys
            .filter((k) => summary(row[k]) !== label)
            .slice(0, 3)
            .map((k) => title(k) + " · " + summary(row[k]))
            .join("     ");
        entries.push({
          title: label,
          detail: ds,
          action: () => drill(label, row, "record"),
          weight: fieldsOf(row).length,
          status: /fail|wait|error/i.test(String(row.status ?? row.state ?? ""))
            ? 2
            : 0,
        });
        if (!keys.length)
          entries[entries.length - 1]!.title = "Record " + (i + 1);
      });
    } else if (model.rows.length === 1 && part.type === "summary") {
      entries.push(...keys.map((k) => property(model.rows[0]!, k)));
    } else if (part.type === "metrics") {
      for (const k of keys) {
        const ns = model.rows
          .map((r) => r[k])
          .filter(
            (v): v is number => typeof v === "number" && Number.isFinite(v),
          );
        if (ns.length)
          entries.push({
            title: title(k),
            detail:
              ns.length === 1
                ? summary(ns[0])
                : Math.min(...ns) +
                  " – " +
                  Math.max(...ns) +
                  " · " +
                  ns.length +
                  " values",
          });
      }
    } else if (part.type === "relations") {
      for (const k of keys) {
        const children = model.rows.flatMap((r) =>
          Array.isArray(r[k]) ? r[k] : record(r[k]) ? [r[k]] : [],
        );
        if (children.length)
          entries.push({
            title: title(k),
            detail: children.length + " related",
            action: () => drill(title(k), children, k),
          });
      }
    } else if (part.type === "status") {
      for (const k of keys) {
        const counts = new Map<string, number>();
        for (const row of model.rows) {
          const state = summary(row[k]);
          counts.set(state, (counts.get(state) ?? 0) + 1);
        }
        for (const [name, n] of counts)
          entries.push({ title: title(k) + " · " + name, detail: String(n) });
      }
    }
  }
  return (
    <Canvas
      view={{
        ...view,
        context: spec?.accent,
        heading: place.label,
        subtitle: model.many
          ? model.rows.length + " records"
          : title(place.app),
        entries,
        actions: [
          {
            label: "Keep visual",
            disabled: !saved || !spec || busy,
            invoke: () => void rate(true),
          },
          {
            label: "Regenerate",
            disabled: !saved || !spec || busy,
            invoke: () => void rate(false),
          },
        ],
        message: note || view.message,
      }}
    />
  );
}
