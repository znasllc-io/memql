import type { Action, CanvasView, Entry } from "./Canvas";
import type { AppSearchGroup, Place } from "./navigation";
import type { ChoiceDeckTrail } from "./choiceDeck";
import { cleanWords } from "./collection";
import { collectionHeading } from "./collectionHeading";
import { title, type Tool } from "./scene";

type CatalogPlace = Extract<Place, { type: "apps" | "context" }>;
type Choice = {
  id: string;
  title: string;
  detail?: string;
  action?: () => void;
};
export type AppPageStep = (
  direction: "next" | "previous" | "show",
  count?: number,
) => boolean;
export interface PageRequest {
  limit?: number;
  origin?: number;
}
export interface AppDirectory extends PageRequest {
  ids: string[];
  start: number;
  sourceKey: string;
  selectStart: (start: number, request?: PageRequest) => void;
  clearFilter?: Action;
  trail?: Omit<ChoiceDeckTrail, "authorityKey">;
}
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

type AppsPlace = Extract<Place, { type: "apps" }>;
function appSearchHistory(place: AppsPlace, open: (p: Place) => void) {
  const current: AppSearchGroup = {
    query: place.search ?? "",
    start: place.start ?? (place.page ?? 0) * batchSize,
    limit: place.limit,
    origin: place.origin,
  };
  const full = { query: "", start: 0 };
  // Older journeys contain only the active query and offset. Recreate its
  // parent as the full directory; all choices still come from the live catalog.
  const groups =
    place.searches?.groups.slice() ??
    (cleanWords(current.query) ? [full, current] : [current]);
  const active = place.searches?.active ?? groups.length - 1;
  groups[active] = current;
  const id = (index: number) => "search-" + index;
  function visit(next: AppSearchGroup[], index: number, start?: number) {
    const group = next[index];
    if (!group) return;
    const saved = start === undefined ? group : { ...group, start };
    const transition: ChoiceDeckTrail["transition"] =
      active === index
        ? place.searches?.transition
        : {
            serial: (place.searches?.transition?.serial ?? 0) + 1,
            from: id(active),
            to: id(index),
            direction: index > active ? "forward" : "backward",
          };
    open({
      ...place,
      search: saved.query,
      start: saved.start,
      limit: saved.limit,
      origin: saved.origin,
      finding: false,
      page: undefined,
      searches: {
        groups: next.map((g, i) => (i === index ? saved : g)),
        active: index,
        transition,
      },
    });
  }
  function submit(raw: string) {
    const query = raw.trim(),
      needle = cleanWords(query);
    if (!needle) return visit(groups, 0);
    if (needle === cleanWords(current.query)) return visit(groups, active);
    visit(
      [...groups, { query, start: 0, limit: current.limit }],
      groups.length,
    );
  }
  function selectStart(start: number, request?: PageRequest) {
    const next = groups.slice();
    next[active] = request
      ? { ...current, start, limit: request.limit, origin: request.origin }
      : { ...current, start };
    visit(next, active);
  }
  const trail: Omit<ChoiceDeckTrail, "authorityKey"> = {
    active,
    transition: place.searches?.transition,
    groups: groups.map((group, index) => ({
      id: id(index),
      label: group.query ? "Search “" + group.query + "”" : "All apps",
      start: group.start,
      open: (start) => visit(groups, index, start),
    })),
  };
  return { trail, submit, selectStart, current };
}
type SearchPlace = Extract<Place, { type: "apps" | "settings" | "context" }>;

// Search commands operate on the current authorized directory. Route updates
// keep both the receipt and unsaved choices while starting a new result set.
export function directorySearch(
  place: SearchPlace,
  open: (place: Place) => void,
  submit?: (query: string) => void,
) {
  const scope = place.type === "context" ? "operations" : place.type;
  const label = place.type === "context" ? "Find operation" : "Search";
  const query = place.search?.trim() ?? "";
  const needle = cleanWords(query);
  const filter =
    submit ??
    ((value: string) =>
      open({
        ...place,
        search: value.trim(),
        ...(place.type === "apps"
          ? { start: 0, origin: undefined, page: undefined }
          : place.type === "context"
            ? { page: 0 }
            : {}),
        finding: false,
      }));
  const clear = needle
    ? { label: "Clear filter", invoke: () => filter("") }
    : undefined;
  const action = {
    label,
    disabled: place.finding || undefined,
    invoke: () => open({ ...place, finding: true }),
  };
  const placeholder =
    place.type === "context"
      ? "Enter an operation name…"
      : "Search " + scope + "…";
  const view: Partial<CanvasView> = place.finding
    ? {
        locked: false,
        command: {
          id: 1,
          label,
          purpose: "filter",
          busy: false,
          submit: filter,
          placeholder,
          cancel: () => open({ ...place, finding: false }),
        },
        draftHint: placeholder,
      }
    : {};
  const subject =
    scope === "apps"
      ? "apps?"
      : scope === "settings"
        ? "settings?"
        : "operations?";
  const searchCommand =
    place.type === "context"
      ? /^(?:find (?:an? )?(?:app|operation)|filter by)\s+(.+)$/i
      : new RegExp(
          `^(?:search(?: (?:an? )?${subject})?(?: for)?|find (?:an? )?${subject}(?: for)?|filter by)(?:\\s+(.+))?$`,
          "i",
        );
  function input(raw: string, step?: AppPageStep) {
    const words = cleanWords(raw);
    if (/^clear (?:the )?(?:filter|search)$/.test(words)) {
      filter("");
      return true;
    }
    if (place.finding) {
      filter(raw);
      return true;
    }
    if (place.type === "apps") {
      const page =
        /^(?:(?:show|give)(?: me)? (?:the )?)?(next|more|previous|prior)(?: (\d+))?(?: (?:apps?|items?|results?))?$/.exec(
          words,
        );
      if (page) {
        const direction =
          page[1] === "previous" || page[1] === "prior" ? "previous" : "next";
        return (
          step?.(direction, page[2] ? Number(page[2]) : undefined) ?? false
        );
      }
      const size =
        /^(?:show|display|give)(?: me)? (\d+) (?:apps?|items?|results?)(?: (?:at a time|per page))?$/.exec(
          words,
        );
      if (size) return step?.("show", Number(size[1])) ?? false;
    }
    if (
      /^(next|more)(?: (?:\d+|topics|apps|settings|operations))?$/.test(words)
    )
      return step?.("next") ?? false;
    if (
      /^(previous|prior)(?: (?:\d+|topics|apps|settings|operations))?$/.test(
        words,
      )
    )
      return step?.("previous") ?? false;
    const match = searchCommand.exec(raw.trim());
    if (!match) return false;
    if (match[1]) filter(match[1]);
    else action.invoke();
    return true;
  }
  return {
    action,
    clear,
    view,
    needle,
    input,
    matches: (...fields: string[]) =>
      !needle || fields.some((field) => cleanWords(field).includes(needle)),
    status: (count: number) =>
      needle
        ? (count ? "Matches for “" : "No matches for “") + query + "”"
        : undefined,
  };
}
export type DirectorySearch = ReturnType<typeof directorySearch>;

export function buildCatalog(
  place: CatalogPlace,
  apps: Map<string, string>,
  manual: Tool[],
  open: (place: Place) => void,
  select: (tool: Tool) => void,
  stepAppPage?: AppPageStep,
): {
  view: Partial<CanvasView>;
  directory?: AppDirectory;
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
  const history =
    place.type === "apps" ? appSearchHistory(place, open) : undefined;
  const search = directorySearch(place, open, history?.submit);
  const { needle, clear: clearFilter, action: findAction, input } = search;
  const turn = (page: number) => open({ ...place, finding: false, page });
  const noun = place.type === "apps" ? "apps" : "operations";
  const matchChoices = (choices: Choice[]) =>
    choices
      .filter((item) => search.matches(item.title))
      .sort((a, b) => a.title.localeCompare(b.title));
  const entries: Entry[] = [];
  const actions: Action[] = [];
  const topic = place.type === "context" ? place.topic : undefined;
  const view: Partial<CanvasView> = {
    ...search.view,
    heading: topic || name,
    subtitle: search.status(1),
    actions,
    entries,
  };
  const emptyText = search.status(0) ?? "No " + noun + " available";
  if (place.type === "apps" && history) {
    const ids = matchChoices(
      [...apps].map(([id, title]) => ({ id, title })),
    ).map((item) => item.id);
    if (!ids.length) view.subtitle = emptyText;
    actions.push(findAction);
    return {
      view,
      directory: {
        ids,
        sourceKey: history.trail.groups[history.trail.active]!.id,
        start: history.current.start,
        limit: history.current.limit,
        origin: history.current.origin,
        selectStart: history.selectStart,
        trail: history.trail,
        clearFilter,
      },
      input: (raw) =>
        input(raw, (direction, count) => {
          stepAppPage?.(direction, count);
          // A directory command at either end must never start new agent work.
          return true;
        }),
    };
  }
  const tools = manual.filter((t) => t.app === app);
  const groups = topics(tools);
  const map = !topic && !needle && groups.length > 1;
  const topicTools = topic
    ? (groups.find(([label]) => label === topic)?.[1] ??
      tools.filter((tool) => title(tool.subject ?? tool.app) === topic))
    : tools;
  const matches = matchChoices(
    topicTools.map((tool) => ({
      id: tool.name,
      title: title(tool.name),
      detail: operationMode(tool),
      action: () => select(tool),
    })),
  );
  const total = map ? groups.length : matches.length;
  const size = map ? topicsPerMap : batchSize;
  const last = Math.max(0, Math.ceil(total / size) - 1);
  const page = Math.max(0, Math.min(place.page ?? 0, last));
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
  if (!place.finding && (needle || topicTools.length > size))
    actions.push(findAction);
  if (clearFilter) actions.push(clearFilter);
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
    view.subtitle = emptyText;
  } else {
    // Reveal only batches the person explicitly opened. Earlier groups remain
    // on the same receipt and are reachable through its scroll surface and rail.
    for (let i = 0; i <= page; i++) {
      const start = i * size;
      const batch = matches.slice(start, start + size);
      const heading = collectionHeading(
        title(noun),
        !!needle,
        start,
        start + batch.length,
        total,
      );
      const anchor = "batch-" + i;
      if (i) entries.push({ title: "", kind: "divider" });
      entries.push(
        {
          title: heading.announcement,
          collectionHeading: heading,
          kind: "section",
          anchor,
        },
        ...batch,
      );
    }
    view.receipt = { anchor: "batch-" + page };
  }
  return {
    view,
    input: (raw) =>
      input(raw, (direction) => {
        const advance = direction === "previous" ? previous : next;
        if (!advance) return false;
        advance();
        return true;
      }),
  };
}
