import { problem, type MeliMessage } from "./problems";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Canvas, type CanvasView, type Entry, type Action } from "./Canvas";
import {
  declaration,
  localSpec,
  localPage,
  pageArgs,
  validatedPage,
  readCommand,
  type Browse,
  type BrowsePage,
  type BrowseCommand,
} from "./collection";
import { fieldsOf, rowLabel, title, type Data, type Tool } from "./scene";
import type { Request } from "./data";
import {
  Receipt,
  sectionGroups,
  flattenGroups,
} from "./receipt";
import type { Place } from "./navigation";
type CollectionPlace = Extract<Place, { type: "collection" }>;
type Picker =
  | { type: "value"; key: string }
  | { type: "fields" | "filters" }
  | null;
export type ReadInput = { place: Place; submit: (s: string) => void };
export function Collection({
  place,
  tool,
  view,
  request,
  open,
  register,
  goal,
  receipt,
  switchCollection,
}: {
  place: CollectionPlace;
  tool: Tool;
  view: CanvasView;
  request: Request;
  open: (p: Place) => void;
  register: (handler: ReadInput | null) => void;
  goal: (words: string) => void;
  receipt: Receipt;
  switchCollection: (words: string) => boolean;
}) {
  const { local } = place,
    scope = place.app + "/" + place.tool + (local ? "/" + local.path : "");
  const base = useMemo(
    () =>
      local
        ? localSpec(place.name, local.rows, local.schema)
        : declaration(tool)!,
    [local, tool, place.name],
  );
  const [b, setBrowse] = useState(
    () => receipt.versions.get(scope) ?? place.browse,
  );
  const batchId = receipt.currentBatch.get(scope);
  const initialBatch = receipt.sections.find(s => s.type === "batch" && s.id === batchId) ?? receipt.sections
    .filter(
      (s) => s.type === "batch" && s.app === place.app && s.tool === place.tool && (!s.scope || s.scope === scope),
    )
    .at(-1);
  const [page, setPage] = useState<BrowsePage | null>(() =>
      initialBatch?.type === "batch" ? initialBatch.page : null,
    ),
    [error, fail] = useState<MeliMessage>(""),
    [message, notify] = useState(""),
    [picker, setPicker] = useState<Picker>(null),
    [busy, lock] = useState(false);
  const [anchor, focus] = useState(() => {
    const latest = receipt.sections.at(-1);
    return latest?.type === "detail" ? latest.id : initialBatch?.id ?? 0;
  });
  const [actions, setActions] = useState<"sort" | null>(null);
  const [editedFields, setEditedFields] = useState<string[]>([]);
  const active = useRef<AbortController | null>(null),
    lastRequest = useRef<{ browse: Browse; group?: number } | null>(null);
  const batchGroup = useRef(initialBatch?.type === "batch" ? initialBatch.groupId ?? initialBatch.id : undefined);
  useEffect(
    () => () => {
      active.current?.abort();
    },
    [],
  );
  function adopt(next: Browse) {
    receipt.versions.set(scope, next);
    setBrowse(next);
  }
  async function load(next: Browse, group?: number) {
    if (active.current) return;
    const absent = base.required.find((k) => !next.filters[k]);
    if (absent) {
      adopt(next);
      setPicker({ type: "value", key: absent });
      notify("Enter " + title(absent) + ".");
      return;
    }
    const ctrl = new AbortController();
    active.current = ctrl;
    lastRequest.current = { browse: next, group };
    lock(true);
    notify("");
    fail("");
    setPicker(null);
    setActions(null);
    const cacheKey = JSON.stringify([scope, local?.path, pageArgs(next, base)]);
    try {
      let loaded = receipt.pages.get(cacheKey);
      if (!loaded) {
        loaded = local
          ? localPage(local.rows, base, next)
          : validatedPage(
              await request(
                "/utcp/tools/" + encodeURIComponent(tool.name),
                "POST",
                pageArgs(next, base),
                ctrl.signal,
              ),
              next,
            );
      }
      if (ctrl.signal.aborted) return;
      receipt.pages.set(cacheKey, loaded);
      const all = [
        ...new Set([...base.fields, ...loaded.rows.flatMap(fieldsOf)]),
      ];
      const selected = next.fields.length ? next.fields : chooseFields(all);
      const stored = group === undefined ? undefined : receipt.sections.find(s =>
        s.type === "batch" && (s.groupId ?? s.id) === group && s.browse.cursor === next.cursor);
      const id = stored?.id ?? receipt.add({
        type: "batch",
        groupId: group,
        scope,
        app: place.app,
        tool: place.tool,
        label: title(place.name),
        browse: next,
        page: loaded,
        fields: selected,
      });
      batchGroup.current = group ?? id;
      receipt.currentBatch.set(scope, id);
      focus(id);
      setPage(loaded);
      adopt(next);
    } catch (e) {
      if (!ctrl.signal.aborted)
        fail(problem(e, "Meli couldn’t load these records."));
    } finally {
      if (active.current === ctrl) {
        active.current = null;
        if (!ctrl.signal.aborted) lock(false);
      }
    }
  }
  const started = useRef(false);
  useEffect(() => {
    if (!started.current) {
      started.current = true;
      if (receipt.applied.has(place)) return;
      receipt.applied.add(place);
      if (place.initialWords) submit(place.initialWords);
      else if (place.browse.started) void load(place.browse);
    }
  }, []);
  const available = useMemo(
    () => [
      ...new Set([...base.fields, ...(page?.rows ?? []).flatMap(fieldsOf)]),
    ],
    [base, page],
  );
  const spec = useMemo(
    () => ({ ...base, fields: available }),
    [base, available],
  );
  const fields = b.fields.filter((k) => available.includes(k));
  const preferred = fields.length
    ? fields
    : [...available].sort((a, c) => rank(a) - rank(c)).slice(0, 3);
  function rank(k: string) {
    return /^(?:title|name|displayName|label)$/i.test(k)
      ? 0
      : /^(?:kind|type|status|state|createdAt)$/i.test(k)
        ? 1
        : /^(?:id|.*Id)$/i.test(k)
          ? 3
          : 2;
  }
  function chooseFields(keys: string[]) {
    return [...keys].sort((a, c) => rank(a) - rank(c)).slice(0, 3);
  }
  function change(delta: Partial<Browse>) {
    void load({ ...b, ...delta, started: true });
  }
  function start(sort = b.sort, filters = b.filters) {
    change({ cursor: "", prior: [], sort, filters });
  }
  function setFilter(key: string, raw: string) {
    const value = raw.trim();
    if (!value) {
      notify("Enter a value for " + title(key) + ".");
      return;
    }
    const def = spec.filters[key];
    if (!def) {
      notify("That filter is unavailable.");
      return;
    }
    const valid = Array.isArray(def.enum)
      ? def.enum.find(
          (entry) =>
            typeof entry === "string" &&
            entry.toLowerCase() === value.toLowerCase(),
        )
      : value;
    if (
      typeof valid !== "string" ||
      value.length >
        Math.min(2048, typeof def.maxLength === "number" ? def.maxLength : 2048)
    ) {
      notify(
        Array.isArray(def.enum)
          ? "Choose " + def.enum.join(", ") + "."
          : "Enter a shorter filter value.",
      );
      return;
    }
    const filters: Record<string, string> = {
      ...b.filters,
      [key]: valid,
      ...((key === "pipelineId" || key === "producedByRunId") &&
      spec.filters.source
        ? { source: "pipeline" }
        : {}),
    };
    const missing = spec.required.find((k) => !filters[k]);
    change({ filters, cursor: "", prior: [], started: !missing });
  }
  function detail(
    row: Data,
    label: string,
    app = place.app,
    toolName = place.tool,
  ) {
    focus(
      receipt.add({
        type: "detail",
        app,
        tool: toolName,
        label,
        record: row,
        fields: fieldsOf(row),
      }),
    );
    setPicker(null);
    notify("");
  }
  function openRecord(index: number) {
    const row = page?.rows[index];
    if (!row) {
      notify("Choose a record on this page.");
      return;
    }
    detail(row, rowLabel(row, preferred));
  }
  function command(cmd: BrowseCommand) {
    switch (cmd.type) {
      case "next":
        if (!b.started) {
          start();
          return;
        }
        if (page?.cursor)
          void load({ ...b, cursor: page.cursor, prior: [...b.prior, b.cursor] }, batchGroup.current);
        else
          notify(
            page
              ? "This is the last page."
              : "Wait for this page to finish loading.",
          );
        return;
      case "previous":
        if (b.prior.length)
          void load({ ...b, cursor: b.prior.at(-1)!, prior: b.prior.slice(0, -1) }, batchGroup.current);
        else notify("This is the first page.");
        return;
      case "start":
        start(cmd.sort);
        return;
      case "clear":
        if (spec.required.length) {
          const filters = Object.fromEntries(
            Object.entries(b.filters).filter(([key]) =>
              spec.required.includes(key),
            ),
          );
          change({ filters, cursor: "", prior: [] });
        } else start(b.sort, {});
        return;
      case "filters":
        setPicker({ type: "filters" });
        notify("");
        return;
      case "fields":
        setEditedFields(preferred);
        setPicker({ type: "fields" });
        notify("");
        return;
      case "filter":
        if (cmd.value) setFilter(cmd.key, cmd.value);
        else {
          setPicker({ type: "value", key: cmd.key });
          notify("Enter " + title(cmd.key) + " in the composer.");
        }
        return;
      case "columns":
        change({ fields: cmd.keys });
        return;
      case "open":
        openRecord(cmd.index);
        return;
      case "help":
        setPicker(null);
        notify(
          "Choose a starting order or filter. After opening a page, say “next 10” or “open record 2”.",
        );
        return;
      case "goal":
        goal(cmd.text);
        return;
      case "error":
        notify(cmd.text);
        return;
    }
  }
  function submit(raw: string) {
    if (/^cancel$/i.test(raw.trim())) {
      setPicker(null);
      notify("");
      return;
    }
    if (picker?.type === "value") {
      setFilter(picker.key, raw);
      return;
    }
    if (
      picker?.type === "fields" &&
      !/^(?:show|use|select|fields?|columns?)\b/i.test(raw)
    ) {
      command(readCommand("show only " + raw, spec));
      return;
    }
    if (switchCollection(raw)) return;
    const subject = raw
      .trim()
      .replace(/^(?:open|show(?: me)?|inspect)\s+(?:the )?/i, "")
      .toLowerCase();
    if (subject !== raw.trim().toLowerCase()) {
      const matches = (page?.rows ?? []).filter(
        (r) => rowLabel(r, preferred).toLowerCase() === subject,
      );
      if (matches.length === 1) {
        detail(matches[0]!, rowLabel(matches[0]!, preferred));
        return;
      }
    }
    command(readCommand(raw, spec));
  }
  useLayoutEffect(() => {
    register({ place, submit });
    return () => register(null);
  });
  useLayoutEffect(() => {
    if (picker?.type !== "value" && picker?.type !== "fields") return;
    document
      .querySelector<HTMLInputElement>(".contour input.compose")
      ?.focus({ preventScroll: true });
    const cancel = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        setPicker(null);
        notify("");
      }
    };
    window.addEventListener("keydown", cancel);
    return () => window.removeEventListener("keydown", cancel);
  }, [picker]);
  const filters = Object.keys(spec.filters);
  const actionsList: Action[] = [],
    menu: Action[] = [],
    entries: Entry[] = [];
  const queryFilter = (key: string) => command({ type: "filter", key });

  const groups = sectionGroups(receipt, detail, (rows, name, app, tool, path) =>
    open({
      type: "collection",
      receiptId: place.receiptId,
      app,
      tool,
      name,
      browse: {
        started: false,
        cursor: "",
        prior: [],
        sort: "",
        filters: {},
        fields: [],
      },
      local: { rows, schema: {}, path },
    }),
  );
  entries.push(...flattenGroups(groups));
  const chooserAnchor = "picker-" + (picker?.type ?? actions ?? "start");
  const chooser = (text: string) => {
    if (entries.length) entries.push({ kind: "divider", title: "" });
    entries.push({ kind: "section", title: text, anchor: chooserAnchor });
  };
  if (picker || actions) {
    actionsList.push({
      label: "Cancel",
      invoke: () => {
        setPicker(null);
        setActions(null);
        notify("");
      },
    });
    if (actions === "sort") {
      chooser("Choose an order");
      for (const sort of spec.sorts)
        entries.push({ title: title(sort) + " 10", action: () => start(sort) });
    }
    if (picker?.type === "filters") {
      chooser("Choose a filter");
      for (const key of filters)
        entries.push({
          title: title(key),
          detail: b.filters[key] || undefined,
          action: () => queryFilter(key),
        });
    }
    if (picker?.type === "value") {
      chooser("Filter by " + title(picker.key));
      const def = spec.filters[picker.key];
      entries.push({
        title:
          typeof def?.description === "string"
            ? def.description
            : "Enter a value in the composer.",
      });
      if (Array.isArray(def?.enum))
        for (const val of def.enum
          .filter((v): v is string => typeof v === "string")
          .slice(0, 20))
          entries.push({
            title: val,
            action: () => setFilter(picker.key, val),
          });
      if (b.filters[picker.key] && !spec.required.includes(picker.key))
        actionsList.push({
          label: "Remove filter",
          invoke: () => {
            const filters = { ...b.filters };
            delete filters[picker.key];
            start(b.sort, filters);
          },
        });
    }
    if (picker?.type === "fields") {
      chooser("Select up to four fields");
      actionsList.push({
        label: "Apply fields",
        disabled: !editedFields.length,
        invoke: () => command({ type: "columns", keys: editedFields }),
      });
      for (const k of available) {
        const on = editedFields.includes(k);
        entries.push({
          title: title(k),
          detail: on ? "Selected" : "",
          action: () => {
            if (on) setEditedFields(editedFields.filter((f) => f !== k));
            else if (editedFields.length < 4)
              setEditedFields([...editedFields, k]);
            else notify("Choose up to four fields.");
          },
        });
      }
    }
  } else {
    if (!b.started && !place.detailOnly) {
      chooser("How would you like to start?");
      for (const sort of spec.sorts)
        entries.push({ title: title(sort) + " 10", action: () => start(sort) });
      if (!spec.sorts.length)
        entries.push({ title: "First 10", action: () => start("") });
      for (const key of filters.slice(0, 2))
        entries.push({
          title: "Filter by " + title(key),
          action: () => queryFilter(key),
        });
    }
    if (b.started && page?.cursor)
      actionsList.push({
        label: "Load more records",
        disabled: busy,
        invoke: () => command({ type: "next" }),
      });
    if (error)
      actionsList.push({
        label: "Retry",
        invoke: () => lastRequest.current && void load(lastRequest.current.browse, lastRequest.current.group),
      });
    if (filters.length)
      menu.push({
        label: "Filters",
        invoke: () => command({ type: "filters" }),
      });
    if (spec.sorts.length)
      menu.push({ label: "Sort order", invoke: () => setActions("sort") });
    if (available.length)
      menu.push({
        label: "Displayed fields",
        invoke: () => command({ type: "fields" }),
      });
    if (Object.keys(b.filters).some((k) => !spec.required.includes(k)))
      menu.push({
        label: "Clear filters",
        invoke: () => command({ type: "clear" }),
      });

  }
  return (
    <Canvas
      view={{
        ...view,
        key: "receipt/" + place.receiptId,
        receipt: {
          leftScroll: true,
          anchor:
            picker || actions || (!b.started && !place.detailOnly)
              ? chooserAnchor
              : "section-" + anchor,
        },
        heading: title(place.name),
        trail: view.trail ?? title(place.app),
        subtitle: undefined,
        actionMenu: menu,
        actions: actionsList,
        entries,
        locked: false,
        ask: submit,
        command:
          picker?.type === "value"
            ? {
                label: title(picker.key),
                id: 100 + filters.indexOf(picker.key),
                purpose: "filter",
                busy,
                submit,
                cancel: () => {
                  setPicker(null);
                  notify("");
                },
              }
            : undefined,
        draftHint:
          picker?.type === "value"
            ? "Enter " + title(picker.key) + "…"
            : picker?.type === "fields"
              ? "Enter field names…"
              : "Ask about these " + place.name + "…",
        message: error || message || view.message,
      }}
    />
  );
}
