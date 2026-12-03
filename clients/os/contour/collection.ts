import {
  contentOf,
  fieldsOf,
  record,
  title,
  type Data,
  type Tool,
} from "./scene";
export const pageSize = 10;
export interface Browse {
  sort: string;
  filters: Record<string, string>;
  cursor: string;
  prior: string[];
  fields: string[];
  started: boolean;
}
export interface CollectionSpec {
  name: string;
  sorts: string[];
  filters: Record<string, Data>;
  fields: string[];
  dateKey?: string;
  required: string[];
}
export interface BrowsePage {
  rows: Data[];
  cursor: string;
  total?: number;
}
export const cleanWords = (s: string) =>
  s
    .trim()
    .toLowerCase()
    .replace(/[’']/g, "")
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
const fieldName = (v: string) => cleanWords(title(v));
export function declaration(tool: Tool): CollectionSpec | null {
  if (tool.kind !== "query" || !tool.collection) return null;
  const properties = record(tool.input.properties) ? tool.input.properties : {};
  const sort = properties.sort;
  const sorts =
    record(sort) && Array.isArray(sort.enum)
      ? sort.enum.filter(
          (s): s is string => typeof s === "string" && !!s.trim(),
        )
      : [];
  const filters: Record<string, Data> = {};
  for (const key of fieldsOf(properties)) {
    const f = properties[key];
    if (
      !["sort", "cursor", "limit", "offset", "pageSize"].includes(key) &&
      record(f) &&
      f.type === "string"
    )
      filters[key] = f;
  }
  const out = record(tool.output.properties)
    ? tool.output.properties.rows
    : undefined;
  const schema =
    record(out) && record(out.items) && record(out.items.properties)
      ? out.items.properties
      : {};
  const required = Array.isArray(tool.input.required)
    ? tool.input.required.filter(
        (k): k is string => typeof k === "string" && Object.hasOwn(filters, k),
      )
    : [];
  return {
    name: tool.collection,
    sorts,
    filters,
    fields: fieldsOf(schema),
    required,
  };
}
export function localSpec(
  name: string,
  rows: Data[],
  schema: Data,
): CollectionSpec {
  const model = contentOf(rows, schema),
    dateKey = model.fields.find(
      (k) =>
        /^(?:createdAt|created_at|publishedAt|published_at|timestamp|date)$/i.test(
          k,
        ) &&
        rows.some(
          (r) =>
            typeof r[k] === "string" &&
            Number.isFinite(Date.parse(String(r[k]))),
        ),
    );
  return {
    name,
    sorts: dateKey ? ["newest", "oldest"] : [],
    filters: Object.fromEntries(
      model.fields
        .filter((k) => model.types[k] === "string")
        .map((k) => [k, { type: "string" }]),
    ),
    fields: model.fields,
    required: [],
    dateKey,
  };
}
export function initialBrowse(spec: CollectionSpec, args: Data = {}): Browse {
  return {
    started: false,
    cursor: "",
    prior: [],
    fields: [],
    sort:
      typeof args.sort === "string" && spec.sorts.includes(args.sort)
        ? args.sort
        : (spec.sorts[0] ?? ""),
    filters: Object.fromEntries(
      Object.keys(spec.filters).flatMap((k) =>
        typeof args[k] === "string" && args[k] !== "" ? [[k, args[k]]] : [],
      ),
    ),
  };
}
export function validatedPage(value: unknown, browse: Browse): BrowsePage {
  if (
    !record(value) ||
    !Array.isArray(value.rows) ||
    value.rows.length > pageSize ||
    value.rows.some((row) => !record(row)) ||
    typeof value.cursor !== "string"
  )
    throw Error("This collection returned an invalid page.");
  if (
    value.cursor &&
    (value.rows.length === 0 ||
      [browse.cursor, ...browse.prior].includes(value.cursor))
  )
    throw Error(
      "This collection returned a repeated or empty continuation page.",
    );
  return {
    rows: value.rows as Data[],
    cursor: value.cursor,
    ...(Number.isSafeInteger(value.total) && Number(value.total) >= 0
      ? { total: Number(value.total) }
      : {}),
  };
}
export function pageArgs(b: Browse, spec: CollectionSpec): Data {
  return {
    ...Object.fromEntries(
      Object.entries(b.filters).filter(([k]) => Object.hasOwn(spec.filters, k)),
    ),
    ...(b.sort && spec.sorts.includes(b.sort) ? { sort: b.sort } : {}),
    ...(b.cursor ? { cursor: b.cursor } : {}),
  };
}
export function localPage(
  data: Data[],
  spec: CollectionSpec,
  b: Browse,
): BrowsePage {
  let rows = data.filter((row) =>
    Object.entries(b.filters).every(([k, v]) =>
      String(row[k] ?? "")
        .toLocaleLowerCase()
        .includes(v.toLocaleLowerCase()),
    ),
  );
  const dateKey = spec.dateKey;
  if (dateKey && b.sort) {
    const time = (r: Data) => Date.parse(String(r[dateKey]));
    rows.sort((a, c) => {
      const x = time(a),
        y = time(c);
      return Number.isFinite(x) && Number.isFinite(y)
        ? b.sort === "oldest"
          ? x - y
          : y - x
        : Number.isFinite(x)
          ? -1
          : Number.isFinite(y)
            ? 1
            : 0;
    });
  }
  const start = Number.parseInt(b.cursor) || 0;
  return {
    rows: rows.slice(start, start + pageSize),
    total: rows.length,
    cursor: rows.length > start + pageSize ? String(start + pageSize) : "",
  };
}
export type BrowseCommand =
  | { type: "next" | "previous" | "filters" | "fields" | "clear" | "help" }
  | { type: "start"; sort: string }
  | { type: "filter"; key: string; value?: string }
  | { type: "columns"; keys: string[] }
  | { type: "open"; index: number }
  | { type: "goal"; text: string }
  | { type: "error"; text: string };
export function readCommand(raw: string, spec: CollectionSpec): BrowseCommand {
  const txt = raw
      .trim()
      .replace(/[?.!]$/, "")
      .replace(/^(?:please\s+|can you\s+|could you\s+)+/i, ""),
    words = cleanWords(txt)
      .replace(/\blatest\b/g, "newest")
      .replace(/\bearliest\b/g, "oldest");
  const noun = cleanWords(spec.name);
  const s =
    noun && words.endsWith(" " + noun)
      ? words.slice(0, -noun.length - 1)
      : words;
  if (
    /^(next|more|show more|show (?:me )?(?:the )?next|next page)(?: (?:ten|10|page|records|items))*$/.test(
      s,
    )
  )
    return { type: "next" };
  if (
    /^(?:previous|prev|back|last page|show (?:me )?(?:the )?previous)(?: (?:ten|10|page|records|items))*$/.test(
      s,
    )
  )
    return { type: "previous" };
  if (/^(?:clear|reset|remove)(?: all)? filters?$/.test(s))
    return { type: "clear" };
  if (/^(filters?|narrow|filter by|narrow it down)$/.test(s))
    return { type: "filters" };
  if (/^(?:fields|columns|choose fields|select fields|change columns)$/.test(s))
    return { type: "fields" };
  if (/^(help|options|suggestions|where should i start)$/.test(s))
    return { type: "help" };
  const sort = spec.sorts.find((k) =>
    new RegExp("\\b" + cleanWords(k).replace(/ /g, "\\s+") + "\\b").test(s),
  );
  if (
    sort &&
    /^(?:show |sort |order |start |the |newest|oldest|latest|earliest)/.test(s)
  )
    return { type: "start", sort };
  if (/^(?:show |start with )?(?:first|next) (?:10|ten)$/.test(s))
    return { type: "start", sort: spec.sorts[0] ?? "" };
  const filter =
    /^(?:filter(?:\s+(?:by|on))?|search(?:\s+for)?|narrow(?:\s+by)?|where)\s+(.+)$/i.exec(
      txt,
    );
  if (filter) {
    const rest = filter[1]!.trim(),
      keys = Object.keys(spec.filters);
    const aliases = keys
      .flatMap((key) => {
        const names = [key, title(key)];
        if (/Id$/.test(key)) {
          const short = key.slice(0, -2);
          if (
            !keys.some(
              (other) => other !== key && fieldName(other) === fieldName(short),
            )
          )
            names.push(short, title(short));
        }
        return names.map((name) => ({ name, key }));
      })
      .sort((a, b) => b.name.length - a.name.length);
    const match = aliases.find(({ name }) => {
      const text = rest.toLowerCase(),
        word = name.toLowerCase();
      return (
        text === word ||
        [" ", "=", ":"].some((separator) => text.startsWith(word + separator))
      );
    });
    if (match) {
      const { key: field, name } = match;
      return {
        type: "filter",
        key: field,
        value:
          rest
            .slice(name.length)
            .replace(/^(?:\s*[:=]\s*|\s+(?:is|equals|contains)\s+|\s+)/i, "")
            .trim() || undefined,
      };
    }
    if (/^search/i.test(txt) && spec.filters.search)
      return { type: "filter", key: "search", value: rest };
    return {
      type: "error",
      text:
        "Choose an available filter: " +
        Object.keys(spec.filters).map(title).join(", ") +
        ".",
    };
  }
  const cols =
    /^(?:show (?:only |columns? |fields? )?|(?:select|use) (?:columns? |fields? )|columns? |fields? )(.+)$/i.exec(
      txt,
    );
  if (cols) {
    const labels = cols[1]!.split(/\s*,\s*|\s+and\s+/i);
    const keys = labels.map((l) =>
      spec.fields.find(
        (k) =>
          cleanWords(k) === cleanWords(l) || fieldName(k) === cleanWords(l),
      ),
    );
    if (keys.every((k): k is string => !!k) && keys.length <= 4)
      return { type: "columns", keys: [...new Set(keys)] };
  }
  const position = /^(?:open|inspect|show) (?:record |row |item )?(\d+)$/.exec(
    s,
  );
  if (position) return { type: "open", index: Number(position[1]) - 1 };
  if (
    /^(?:(?:start|create|open|amend|update|change|extend|add to|request) (?:a |the |this |my |current |new )*goal\b|(?:move|assign|delete|deploy|repair|create|rebuild|investigate|add|remove)\s+(?!filters?\b))/i.test(
      s,
    )
  )
    return { type: "goal", text: raw };
  return {
    type: "error",
    text: "Try next 10, choose a filter, open a record, or ask to start or amend a goal.",
  };
}
export function discoverBrowse(
  raw: string,
  tools: Tool[],
  context?: string,
): { tool: Tool; sort?: string } | undefined {
  const s = cleanWords(raw);
  if (
    !/^(?:(?:hey |please |can you |could you )*(?:show|browse|list|find|look at|display|see|open|give me|what (?:are|were|items|records)|what|which|are there|i(?:d like| want) to (?:see|browse)))\b/.test(
      s,
    )
  )
    return;
  const matches = tools.filter(
    (t) =>
      t.collection &&
      t.kind === "query" &&
      (" " + s + " ").includes(" " + cleanWords(t.collection) + " "),
  );
  const scoped = matches.filter((t) => t.app === context),
    tool =
      scoped.length === 1
        ? scoped[0]
        : matches.length === 1
          ? matches[0]
          : undefined;
  if (!tool) return;
  const spec = declaration(tool)!;
  const cmd = readCommand(raw, spec);
  return { tool, sort: cmd.type === "start" ? cmd.sort : undefined };
}
