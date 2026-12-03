export type Data = Record<string, unknown>;
export const record = (v: unknown): v is Data =>
  !!v && typeof v === "object" && !Array.isArray(v);
export const title = (v: string) =>
  v
    .replace(/([a-z])([A-Z])/g, "$1 $2")
    .replace(/[_:.\-/]+/g, " ")
    .replace(/^./, (c) => c.toUpperCase());
const hidden =
  /password|passphrase|secret|bearer|token|credential|private.?key|authorization|^(__proto__|constructor|prototype)$/i;
export const fieldsOf = (v: Data) =>
  Object.keys(v)
    .filter((k) => /^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$/.test(k) && !hidden.test(k))
    .slice(0, 64);
export const summary = (v: unknown): string =>
  v == null
    ? "—"
    : Array.isArray(v)
      ? `${v.length} items`
      : record(v)
        ? `${fieldsOf(v).length} fields`
        : String(v);
export interface Tool {
  name: string;
  app: string;
  kind: string;
  description: string;
  input: Data;
  output: Data;
}
export function toolsOf(manual: unknown): Tool[] {
  if (!record(manual) || !Array.isArray(manual.tools)) return [];
  return manual.tools.flatMap((t) => {
    if (
      !record(t) ||
      typeof t.name !== "string" ||
      !t.name ||
      t.name.length > 256
    )
      return [];
    const tags = Array.isArray(t.tags)
      ? t.tags.filter((s): s is string => typeof s === "string")
      : [];
    const meta = record(t.x_memql) ? t.x_memql : {};
    const tag = (k: string) =>
      tags.find((v) => v.startsWith(k + ":"))?.slice(k.length + 1);
    const app = String(meta.app || tag("app") || ""),
      kind = String(meta.kind || tag("kind") || "");
    if (!app || !kind || kind === "builtin") return [];
    const inputs = record(t.inputs) ? t.inputs : {},
      properties = record(inputs.properties) ? inputs.properties : {};
    return [
      {
        name: t.name,
        app,
        kind,
        description: String(t.description ?? ""),
        input: record(properties.request) ? properties.request : inputs,
        output: record(t.outputs) ? t.outputs : {},
      },
    ];
  });
}
export const kinds = [
  "collection",
  "relation",
  "detail",
  "form",
  "status",
] as const;
const accents = ["fern", "amber", "blue"] as const;
const partTypes = [
  "summary",
  "records",
  "metrics",
  "relations",
  "status",
] as const;
type Part = { type: (typeof partTypes)[number]; fields: string[] };
export type Scene = {
  version: 1;
  kind: (typeof kinds)[number];
  fields: string[];
  accent: (typeof accents)[number];
  parts?: Part[];
};
function oneOf<T extends string>(v: unknown, options: readonly T[]): v is T {
  return typeof v === "string" && options.includes(v as T);
}
export function checkedScene(value: unknown, keys: string[]): Scene | null {
  const fields = (v: unknown): v is string[] =>
    Array.isArray(v) &&
    v.length <= 16 &&
    v.every((f) => typeof f === "string" && keys.includes(f)) &&
    new Set(v).size === v.length;
  if (
    !record(value) ||
    value.version !== 1 ||
    !oneOf(value.kind, kinds) ||
    !oneOf(value.accent, accents) ||
    !fields(value.fields)
  )
    return null;
  const allowed = value.fields;
  if (
    value.parts !== undefined &&
    !(
      Array.isArray(value.parts) &&
      value.parts.length <= 8 &&
      value.parts.every(
        (p) =>
          record(p) &&
          oneOf(p.type, partTypes) &&
          fields(p.fields) &&
          p.fields.every((k) => allowed.includes(k)),
      )
    )
  )
    return null;
  return {
    version: 1,
    kind: value.kind,
    accent: value.accent,
    fields: value.fields,
    ...(Array.isArray(value.parts)
      ? { parts: value.parts.map((p) => ({ type: p.type, fields: p.fields })) }
      : {}),
  };
}
export interface Content {
  rows: Data[];
  fields: string[];
  types: Record<string, string>;
  many: boolean;
  proposed: unknown;
}
export function contentOf(value: unknown, schema: Data = {}): Content {
  const env = record(value) ? value : {};
  const data =
    Object.hasOwn(env, "data") &&
    (Object.hasOwn(env, "scene") || Object.keys(env).length === 1)
      ? env.data
      : value;
  const wrapped = record(data)
    ? ["rows", "items", "records", "results", "nodes"].find((k) =>
        Array.isArray(data[k]),
      )
    : undefined;
  const source = wrapped && record(data) ? data[wrapped] : data;
  const rows: Data[] = (
    Array.isArray(source) ? source : source == null ? [] : [source]
  ).map((v) => (record(v) ? v : { value: v }));
  const props = record(schema.properties) ? schema.properties : {};
  const rowSchema = wrapped && record(props[wrapped]) ? props[wrapped] : schema;
  const itemSchema = record(rowSchema.items) ? rowSchema.items : rowSchema;
  const properties = record(itemSchema.properties) ? itemSchema.properties : {};
  // Shape comes from the declared schema even when there are no rows.
  const fields = [
    ...new Set([
      ...fieldsOf(properties),
      ...rows.slice(0, 100).flatMap(fieldsOf),
    ]),
  ].slice(0, 64);
  const types = Object.fromEntries(
    fields.map((k) => {
      const def = properties[k],
        v = rows.find((r) => r[k] != null)?.[k];
      return [
        k,
        record(def) && typeof def.type === "string"
          ? def.type
          : Array.isArray(v)
            ? "array"
            : typeof v,
      ];
    }),
  );
  return {
    rows,
    fields,
    types,
    many: Array.isArray(source),
    proposed: env.scene,
  };
}
export function compose(
  content: Content,
  rejected: Scene[] = [],
  proposal?: unknown,
): Scene | null {
  const { fields, types, many } = content;
  const denied = new Set(rejected.map((s) => JSON.stringify(s)));
  const preferred = checkedScene(proposal, fields);
  if (preferred && !denied.has(JSON.stringify(preferred))) return preferred;
  const rank = (k: string) =>
    /^(title|name|label|displayName|subject|statement)$/i.test(k)
      ? 0
      : /^(state|status|phase)$/i.test(k)
        ? 1
        : 2;
  const ordered = [...fields].sort((a, b) => rank(a) - rank(b)).slice(0, 16);
  for (let i = 0; i < Math.max(3, ordered.length * 3); i++) {
    const keys = ordered.length
      ? [
          ...ordered.slice(Math.floor(i / 3) % ordered.length),
          ...ordered.slice(0, Math.floor(i / 3) % ordered.length),
        ]
      : [];
    const parts: Part[] = [
      { type: many ? "records" : "summary", fields: keys },
    ];
    for (const type of ["metrics", "relations", "status"] as const) {
      const subset = keys.filter((k) =>
        type === "metrics"
          ? types[k] === "number"
          : type === "relations"
            ? ["object", "array"].includes(types[k] ?? "")
            : /^(status|state|phase)$/i.test(k),
      );
      if (subset.length) parts.push({ type, fields: subset });
    }
    const candidate: Scene = {
      version: 1,
      kind: many
        ? "collection"
        : parts.some((p) => p.type === "relations")
          ? "relation"
          : "detail",
      fields: keys,
      accent: accents[i % 3]!,
      parts,
    };
    if (!denied.has(JSON.stringify(candidate))) return candidate;
  }
  return null;
}
function canonical(v: unknown): unknown {
  return Array.isArray(v)
    ? v.map(canonical)
    : record(v)
      ? Object.fromEntries(
          Object.keys(v)
            .sort()
            .map((k) => [k, canonical(v[k])]),
        )
      : v;
}
export async function shapeHash(scope: string, schema: Data, content: Content) {
  const key = JSON.stringify(
    canonical({
      version: 1,
      scope,
      schema,
      many: content.many,
      types: content.types,
    }),
  );
  return Array.from(
    new Uint8Array(
      await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key)),
    ),
    (x) => x.toString(16).padStart(2, "0"),
  ).join("");
}
export function rowLabel(row: Data, fields: string[]) {
  const text =
    fields.find(
      (k) => typeof row[k] === "string" && (row[k] as string).trim(),
    ) ?? fields.find((k) => row[k] != null);
  return text ? summary(row[text]) : "Record";
}
