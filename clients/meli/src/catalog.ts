import type { Action, CanvasView, Entry } from "./Canvas";
import type { Place } from "./navigation";
import type { UtilityBatch } from "./GeneratedUtility";
import { cleanWords } from "./collection";
import { title, type Tool } from "./scene";

type CatalogPlace = Extract<Place, { type: "apps" | "context" }>;
type Choice = {
  id: string;
  title: string;
  detail?: string;
  action?: () => void;
};
const batchSize = 6;
const topicsPerMap = 4;

// Meli plans all writes through the harness. A name in the catalog describes
// the task; the detail tells the operator whether opening it leads to a plan.
export function operationMode(tool: Tool) {
  return tool.kind === "query" ? "Read from cluster" : "Plan with agent";
}

// UTCP descriptions may contain whole DSL authoring notes. Keep the leading
// user-facing sentence when it stands on its own. The form carries the inputs.
export function operationPurpose(tool: Tool) {
  const lead = tool.description
    .split(/\n\s*\n|[.!?]\s|\s(?:--|—)\s|\s*\(/, 1)[0]
    ?.trim();
  if (
    !lead ||
    lead.length > 145 ||
    /memql#|\bCLI\b|\bSDK\b|`|#\d+/.test(lead) ||
    lead.replace(/\.$/, "") === "Run " + tool.name
  )
    return undefined;
  return lead.replace(/[.,:;]+$/, "") + ".";
}

function topics(tools: Tool[]) {
  const namespaces = new Set(tools.map((t) => t.subject ?? t.app));
  const groups = new Map<string, Tool[]>();
  for (const tool of tools) {
    const subject =
      namespaces.size > 1
        ? title(tool.subject ?? tool.app)
        : tool.kind === "query"
          ? "Explore records"
          : tool.kind === "mutation"
            ? "Plan changes"
            : "Run work";
    const entries = groups.get(subject) ?? [];
    entries.push(tool);
    groups.set(subject, entries);
  }
  return [...groups.entries()].sort(([a], [b]) => a.localeCompare(b));
}

export function buildCatalog(
  place: CatalogPlace,
  apps: Map<string, string>,
  manual: Tool[],
  open: (place: Place) => void,
  select: (tool: Tool) => void,
): {
  view: Partial<CanvasView>;
  appBatches?: UtilityBatch[];
  input: (text: string) => boolean;
} {
  const app = place.type === "context" ? place.app : undefined;
  const name = app === undefined ? "Available apps" : apps.get(app);
  if (!name)
    return {
      view: {
        heading: "Access changed",
        subtitle: "This context is no longer available.",
        entries: [],
        ask: undefined,
        voice: undefined,
      },
      input: () => false,
    };
  const tools = manual.filter((t) => t.app === app);
  const groups = topics(tools);
  const topic = place.type === "context" ? place.topic : undefined;
  const filter = (value: string) =>
    open({ ...place, search: value.trim(), page: 0, finding: false });
  const needle = cleanWords(place.search ?? "");
  const map = app !== undefined && !topic && !needle && groups.length > 1;
  const topicTools = topic
    ? (groups.find(([label]) => label === topic)?.[1] ??
      tools.filter((tool) => title(tool.subject ?? tool.app) === topic))
    : tools;
  const choices: Choice[] =
    app === undefined
      ? [...apps].map(([id, title]) => ({ id, title }))
      : topicTools.map((tool) => ({
          id: tool.name,
          title: title(tool.name),
          detail: operationMode(tool),
          action: () => select(tool),
        }));
  const matches = choices
    .filter((item) => !needle || cleanWords(item.title).includes(needle))
    .sort((a, b) => a.title.localeCompare(b.title));
  const total = map ? groups.length : matches.length;
  const size = map ? topicsPerMap : batchSize;
  const last = Math.max(0, Math.ceil(total / size) - 1);
  const page = Math.max(0, Math.min(place.page ?? 0, last));
  const turn = (next: number) => open({ ...place, finding: false, page: next });
  const noun = app === undefined ? "apps" : "operations";
  const actions: Action[] = [];
  const previous = page > 0 ? () => turn(page - 1) : undefined;
  const next = page < last ? () => turn(page + 1) : undefined;
  if (previous)
    actions.push({
      label: map ? "Previous topics" : "Previous " + size,
      invoke: previous,
    });
  if (next)
    actions.push({
      label: map
        ? "More topics"
        : "Next " + Math.min(size, total - (page + 1) * size),
      invoke: next,
    });
  const findLabel = app === undefined ? "Find app" : "Find operation";
  if (!place.finding && (needle || choices.length > size))
    actions.push({
      label: findLabel,
      invoke: () => open({ ...place, finding: true }),
    });
  if (needle) actions.push({ label: "Clear filter", invoke: () => filter("") });
  const entries: Entry[] = [];
  const appBatches: UtilityBatch[] | undefined =
    app === undefined ? [] : undefined;
  const view: Partial<CanvasView> = {
    heading: topic || name,
    subtitle: needle ? "Matches for “" + place.search + "”" : undefined,
    actions,
    entries,
    ...(place.finding
      ? {
          locked: false,
          command: {
            id: 1,
            label: findLabel,
            purpose: "filter",
            busy: false,
            submit: filter,
            cancel: () => open({ ...place, finding: false }),
          },
          draftHint:
            app === undefined
              ? "Enter an app name…"
              : "Enter an operation name…",
        }
      : {}),
  };
  if (map) {
    const branches = groups
      .slice(page * size, (page + 1) * size)
      .map(([label, members]) => ({
        label,
        count: members.length,
        sample: "",
        open: () =>
          open({
            ...place,
            type: "context",
            app: app!,
            topic: label,
            page: 0,
            search: "",
            finding: false,
          }),
      }));
    view.subtitle = tools.length + " operations · " + groups.length + " topics";
    entries.push({
      title: "Explore by topic",
      diagram: { origin: "Explore by topic", branches, unit: "operation" },
    });
  } else if (!matches.length) {
    view.subtitle = needle
      ? "No matches for “" + place.search + "”"
      : "No " + noun + " available";
  } else {
    // Reveal only batches the person explicitly opened. Earlier groups remain
    // on the same receipt and are reachable through its scroll surface and rail.
    for (let i = 0; i <= page; i++) {
      const start = i * size;
      const batch = matches.slice(start, start + size);
      const label =
        title(noun) +
        " " +
        (start + 1) +
        "–" +
        (start + batch.length) +
        " of " +
        total;
      const anchor = "batch-" + i;
      if (appBatches) {
        appBatches.push({
          anchor,
          title: label,
          ids: batch.map((row) => row.id),
        });
      } else {
        if (i) entries.push({ title: "", kind: "divider" });
        entries.push({ title: label, kind: "section", anchor }, ...batch);
      }
    }
    view.receipt = { anchor: "batch-" + page };
  }
  function input(raw: string) {
    if (place.finding) {
      filter(raw);
      return true;
    }
    const words = cleanWords(raw);
    if (
      next &&
      /^(next|more)(?: (?:\d+|topics|apps|operations))?$/.test(words)
    ) {
      next();
      return true;
    }
    if (
      previous &&
      /^(previous|prior)(?: (?:\d+|topics|apps|operations))?$/.test(words)
    ) {
      previous();
      return true;
    }
    const find = /^(?:find (?:an? )?(?:app|operation)|filter by)\s+(.+)$/i.exec(
      raw.trim(),
    );
    if (find) {
      filter(find[1]!);
      return true;
    }
    return false;
  }
  return { view, appBatches, input };
}
