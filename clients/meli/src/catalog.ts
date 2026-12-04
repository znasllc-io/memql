import type { Action, CanvasView, Entry } from "./Canvas";
import type { DirectorySearchGroup, Place } from "./navigation";
import type { ChoiceDeckTrail, DeckAnchor } from "./choiceDeck";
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
export type DirectoryPageStep = (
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

export function operationLabel(tool: Tool) {
  return tool.label ?? title(tool.name);
}

// Only a declared direct mutation exposes its own submit action. Other writes use the harness.
export function operationMode(tool: Tool) {
  if (tool.kind === "query") return "Read from cluster";
  return tool.directAction ? "Make changes" : "Plan with agent";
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
            ? (tool.directAction ? "Make changes" : "Plan changes")
            : "Run work";
    const entries = groups.get(subject) ?? [];
    entries.push(tool);
    groups.set(subject, entries);
  }
  return [...groups.entries()].sort(([a], [b]) => a.localeCompare(b));
}

type DirectoryPlace = Extract<Place, { type: "apps" | "settings" }>;
export interface DirectoryDestination {
  label: string;
  noun: string;
}
function directoryHistory(
  place: DirectoryPlace,
  open: (p: Place) => void,
  destinations: ReadonlyMap<string, DirectoryDestination>,
) {
  const current: DirectorySearchGroup = {
    query: place.search ?? "",
    start: place.start ?? (place.page ?? 0) * batchSize,
    limit: place.limit,
    origin: place.origin,
  };
  const full: DirectorySearchGroup = { query: "", start: 0 };
  // Older journeys contain only the active query and offset. Recreate its
  // parent as the full directory; all choices still come from the live catalog.
  const groups =
    place.searches?.groups.slice() ??
    (cleanWords(current.query) ? [full, current] : [current]);
  const requested = place.searches?.active ?? groups.length - 1;
  current.destination = groups[requested]?.destination;
  current.after = groups[requested]?.after;
  current.root = groups[requested]?.root;
  groups[requested] = current;
  const allowed = (g: DirectorySearchGroup) => !g.destination || destinations.has(g.destination);
  const active = allowed(current) ? requested : 0;
  const selected = groups[active]!;
  const id = (index: number) => "search-" + index;
  function visit(next: DirectorySearchGroup[], index: number, start?: number) {
    const group = next[index];
    if (!group || !allowed(group)) return;
    const saved = start === undefined ? group : { ...group, start };
    const transition: ChoiceDeckTrail["transition"] =
      active === index
        ? place.searches?.transition
        : {
            serial: (place.searches?.transition?.serial ?? 0) + 1,
            ...(selected.destination !== group.destination ? { allowLayoutChange: true } : {}),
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
    const root = selected.root ?? (selected.query ? 0 : active);
    if (!needle) return visit(groups, root);
    if (needle === cleanWords(selected.query)) return visit(groups, active);
    visit(
      [...groups, { query, destination: selected.destination, root, start: 0, limit: selected.limit }],
      groups.length,
    );
  }
  function selectStart(start: number, request?: PageRequest) {
    const next = groups.slice();
    next[active] = request
      ? { ...selected, start, limit: request.limit, origin: request.origin }
      : { ...selected, start };
    visit(next, active);
  }
  const visible = groups.map((group, index) => ({ group, index })).filter(({ group }) => allowed(group));
  const trail: Omit<ChoiceDeckTrail, "authorityKey"> = {
    active: visible.findIndex((entry) => entry.index === active),
    transition: place.searches?.transition,
    groups: visible.map(({ group, index }) => ({
      id: id(index),
      after: group.after,
      label: group.query ? "Search “" + group.query + "”"
        : (group.destination && destinations.get(group.destination)?.label) || "All " + place.type,
      start: group.start,
      open: (start) => visit(groups, index, start),
    })),
  };
  function openDestination(destination: string, source?: DeckAnchor) {
    if (!destinations.has(destination)) return;
    const after = source ?? { group: id(active), start: selected.start };
    const index = groups.findIndex((group) => group.destination === destination && !group.query &&
      group.after?.group === after.group && group.after.start === after.start);
    if (index >= 0) visit(groups, index, 0);
    else visit([...groups, { destination, after, query: "", start: 0 }], groups.length);
  }
  return {
    submit, selected, openDestination,
    pagination: {
      trail,
      selectStart,
      start: selected.start,
      limit: selected.limit,
      origin: selected.origin,
      sourceKey: id(active),
    },
  };
}
type SearchPlace = Extract<Place, { type: "apps" | "settings" | "context" }>;

// Search commands operate on the current authorized directory. Route updates
// keep both the receipt and unsaved choices while starting a new result set.
export function directorySearch(
  place: SearchPlace,
  open: (place: Place) => void,
  destinations: ReadonlyMap<string, DirectoryDestination> = new Map(),
) {
  const history =
    place.type === "context" ? undefined : directoryHistory(place, open, destinations);
  const destination = history?.selected.destination;
  const scope = (destination && destinations.get(destination)?.noun) ||
    (place.type === "context" ? "operations" : place.type);
  const label = place.type === "context" ? "Find operation" : "Search";
  const query = (history?.selected.query ?? place.search ?? "").trim();
  const needle = cleanWords(query);
  const filter =
    history?.submit ??
    ((value: string) =>
      open({
        ...place,
        search: value.trim(),
        page: 0,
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
  function input(raw: string, step?: DirectoryPageStep) {
    const words = cleanWords(raw);
    if (/^clear (?:the )?(?:filter|search)$/.test(words)) {
      filter("");
      return true;
    }
    if (place.finding) {
      filter(raw);
      return true;
    }
    if (history) {
      const page = new RegExp(
        `^(?:(?:show|give)(?: me)? (?:the )?)?(next|more|previous|prior)(?: (\\d+))?(?: (?:${subject}|items?|results?))?$`,
      ).exec(words);
      if (page) {
        const direction =
          page[1] === "previous" || page[1] === "prior" ? "previous" : "next";
        step?.(direction, page[2] ? Number(page[2]) : undefined);
        // A paging command at the boundary stays local to the directory.
        return true;
      }
      const size = new RegExp(
        `^(?:show|display|give)(?: me)? (\\d+) (?:${subject}|items?|results?)(?: (?:at a time|per page))?$`,
      ).exec(words);
      if (size) {
        step?.("show", Number(size[1]));
        return true;
      }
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
    pagination: history?.pagination,
    openDestination: history?.openDestination,
    destination,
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
  stepPage?: DirectoryPageStep,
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
  const search = directorySearch(place, open);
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
  if (place.type === "apps" && search.pagination) {
    const ids = matchChoices(
      [...apps].map(([id, title]) => ({ id, title })),
    ).map((item) => item.id);
    if (!ids.length) view.subtitle = emptyText;
    actions.push(findAction);
    return {
      view,
      directory: {
        ids,
        ...search.pagination,
        clearFilter,
      },
      input: (raw) => input(raw, stepPage),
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
    topicTools.map((tool) => {
      const purpose = tool.label && operationPurpose(tool);
      return {
        id: tool.name,
        title: operationLabel(tool),
        detail: purpose ? purpose + " · " + operationMode(tool) : operationMode(tool),
        action: () => select(tool),
      };
    }),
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
      glyph: "previous",
      invoke: previous,
    });
  if (next)
    actions.push({
      label: map
        ? "More topics"
        : "Next " + Math.min(size, total - (page + 1) * size),
      glyph: "next",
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
