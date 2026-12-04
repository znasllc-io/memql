import { relationship } from "./relationships";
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
  subject?: string;
  label?: string;
  directAction?: string;
  collection?: string;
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
    const label = [meta.label, t.title].find(
      (value): value is string => typeof value === "string" &&
        value.trim().length > 0 && value.trim().length <= 256 &&
        value.trim() !== t.name && !/[\u0000-\u001f\u007f]/.test(value),
    );
    const directAction = kind === "mutation" && typeof meta.directAction === "string" &&
      meta.directAction === meta.directAction.trim() && /^[\p{L}][\p{L}\p{M} -]{0,31}$/u.test(meta.directAction)
      ? meta.directAction : undefined;
    const inputs = record(t.inputs) ? t.inputs : {},
      properties = record(inputs.properties) ? inputs.properties : {};
    const namespace =
      typeof meta.qualified === "string" && meta.qualified.includes(".")
        ? meta.qualified.slice(0, meta.qualified.lastIndexOf("."))
        : "";
    return [
      {
        name: t.name,
        ...(label ? { label: label.trim() } : {}),
        ...(directAction ? { directAction } : {}),
        ...(namespace ? { subject: namespace.split("/")[0] } : {}),
        app,
        kind,
        ...(kind === "query" && tag("collection")
          ? { collection: tag("collection") }
          : {}),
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
  "diagram",
  "summary",
  "records",
  "segmented",
  "metrics",
  "relations",
  "status",
] as const;
export type Part = { type: (typeof partTypes)[number]; fields: string[] };
export const maxUtilityPageSize = 24;
export function validPageSize(value: unknown): value is number {
  return (
    typeof value === "number" &&
    Number.isInteger(value) &&
    value >= 1 &&
    value <= maxUtilityPageSize
  );
}
export interface Layout {
  groupBy?: string;
  sectionGap?: "normal" | "wide";
  rowDensity?: "normal" | "compact";
  actionPlacement?: "above" | "below";
  pageSize?: number;
  rowDividers?: "none" | "line";
  selectionIndicator?: "circle" | "check" | "highlight";
  choiceIcons?: "auto" | "show" | "hide" | "only";
}
export type Scene = {
  layout?: Layout;
  version: 1;
  kind: (typeof kinds)[number];
  fields: string[];
  accent: (typeof accents)[number];
  parts?: Part[];
};
function oneOf<T extends string>(v: unknown, options: readonly T[]): v is T {
  return typeof v === "string" && options.includes(v as T);
}
export function checkedScene(
  value: unknown,
  keys: string[],
  segmented = false,
): Scene | null {
  const fields = (v: unknown): v is string[] =>
    Array.isArray(v) &&
    v.length <= 16 &&
    v.every((f) => typeof f === "string" && keys.includes(f)) &&
    new Set(v).size === v.length;
  if (
    !record(value) ||
    Object.keys(value).some(
      (k) =>
        !["version", "kind", "accent", "fields", "parts", "layout"].includes(k),
    ) ||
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
          Object.keys(p).every((k) => k === "type" || k === "fields") &&
          oneOf(p.type, partTypes) &&
          fields(p.fields) &&
          p.fields.every((k) => allowed.includes(k)),
      )
    )
  )
    return null;
  const layout = value.layout;
  if (
    layout !== undefined &&
    (!record(layout) ||
      Object.keys(layout).some(
        (k) =>
          ![
            "groupBy",
            "sectionGap",
            "rowDensity",
            "actionPlacement",
            "pageSize",
            "rowDividers",
            "selectionIndicator",
            "choiceIcons",
          ].includes(k),
      ) ||
      (layout.groupBy !== undefined &&
        (typeof layout.groupBy !== "string" ||
          !allowed.includes(layout.groupBy))) ||
      (layout.sectionGap !== undefined &&
        !oneOf(layout.sectionGap, ["normal", "wide"] as const)) ||
      (layout.rowDensity !== undefined &&
        !oneOf(layout.rowDensity, ["normal", "compact"] as const)) ||
      (layout.actionPlacement !== undefined &&
        !oneOf(layout.actionPlacement, ["above", "below"] as const)) ||
      (layout.rowDividers !== undefined &&
        !oneOf(layout.rowDividers, ["none", "line"] as const)) ||
      (layout.selectionIndicator !== undefined &&
        !oneOf(layout.selectionIndicator, ["circle", "check", "highlight"] as const)) ||
      (layout.choiceIcons !== undefined &&
        !oneOf(layout.choiceIcons, ["auto", "show", "hide", "only"] as const)) ||
      (layout.pageSize !== undefined && !validPageSize(layout.pageSize)))
  )
    return null;
  const hasSegments = Array.isArray(value.parts) && value.parts.some(p => p.type === "segmented");
  if (record(layout)) {
    const styledChoices = layout.selectionIndicator !== undefined || layout.choiceIcons !== undefined;
    const hasChoices = Array.isArray(value.parts) &&
      value.parts.some(p => p.type === "summary" || p.type === "records" || p.type === "segmented");
    if (styledChoices && (value.kind !== "collection" || !hasChoices)) return null;
    if (layout.choiceIcons === "only" && !hasSegments) return null;
  }
  if (
    Array.isArray(value.parts) &&
    hasSegments &&
    (!segmented ||
      value.parts.length !== 1 ||
      !value.parts[0].fields.length ||
      (record(layout) &&
        (layout.pageSize !== undefined || layout.rowDividers === "line" ||
          (layout.selectionIndicator !== undefined && layout.selectionIndicator !== "highlight"))))
  )
    return null;
  return {
    version: 1,
    kind: value.kind,
    accent: value.accent,
    fields: value.fields,
    ...(record(layout) ? { layout: layout as Layout } : {}),
    ...(Array.isArray(value.parts)
      ? { parts: value.parts.map((p) => ({ type: p.type, fields: p.fields })) }
      : {}),
  };
}
export interface Content {
  /** This view can bind a small, mutually exclusive group to live actions. */
  segmented?: boolean;
  categories?: string[];
  relation?: { field: string; label: string; parent: Data };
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
  let wrapped = record(data)
    ? ["rows", "items", "records", "results", "nodes"].find((k) =>
        Array.isArray(data[k]),
      )
    : undefined;
  let relation: Content["relation"];
  if (!wrapped && record(data)) {
    const arrays = fieldsOf(data).filter(
      (k) => Array.isArray(data[k]) && (data[k] as unknown[]).some(record),
    );
    if (arrays.length === 1) {
      const field = arrays[0]!;
      const others = fieldsOf(data).filter((k) => k !== field);
      const key = others.find(
        (k) =>
          /^(name|title|displayName|label)$/.test(k) &&
          typeof data[k] === "string",
      );
      // Preserve parent identity for relationship reads. A generic record with
      // several collections stays a detail with independently browsable relations.
      if (key || others.length === 0) {
        wrapped = field;
        relation = {
          field,
          label: key ? String(data[key]) : title(field),
          parent: Object.fromEntries(others.map((k) => [k, data[k]])),
        };
      }
    }
  }
  const source = wrapped && record(data) ? data[wrapped] : data;
  const rows: Data[] = (
    Array.isArray(source) ? source : source == null ? [] : [source]
  ).map((v) => (record(v) ? v : { value: v }));
  const props = record(schema.properties) ? schema.properties : {};
  const container = wrapped ? props[wrapped] : undefined;
  const rowSchema = record(container) ? container : schema;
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
    relation,
    categories: fields.filter((k) => {
      const def = properties[k];
      return record(def) && Array.isArray(def.enum);
    }),
    proposed: env.scene,
  };
}
// Defaults and an omitted legacy property describe the same visual choice.
export function sceneKey(scene: Scene) {
  const segmented = scene.parts?.some(part => part.type === "segmented");
  const icons = scene.layout?.choiceIcons;
  return JSON.stringify([
    scene.version,
    scene.kind,
    scene.fields,
    scene.accent,
    scene.parts?.map((part) => [part.type, part.fields]),
    scene.layout?.groupBy ?? "",
    scene.layout?.sectionGap ?? "normal",
    scene.layout?.rowDensity ?? "normal",
    scene.layout?.actionPlacement ?? "below",
    scene.layout?.rowDividers ?? "none",
    scene.layout?.pageSize ?? null,
    segmented ? "highlight" : scene.layout?.selectionIndicator ?? "circle",
    !icons || icons === "auto" ? (segmented ? "auto" : "hide") : icons,
  ]);
}
export function compose(
  content: Content,
  rejected: Scene[] = [],
  proposal?: unknown,
): Scene | null {
  const { fields, types, many } = content;
  const denied = new Set(rejected.map(sceneKey));
  const preferred = checkedScene(proposal, fields, content.segmented);
  if (preferred && !denied.has(sceneKey(preferred))) return preferred;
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
    const diagram = relationship(content, keys);
    const parts: Part[] = [
      ...(diagram ? [{ type: "diagram" as const, fields: keys }] : []),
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
      ...(diagram ? { layout: { sectionGap: "normal" as const } } : {}),
    };
    if (!denied.has(sceneKey(candidate))) return candidate;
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
export function sceneSignature(scope: string, schema: Data, content: Content) {
  return JSON.stringify(
    canonical({
      version: 1,
      scope,
      relationship: content.relation?.field,
      schema,
      many: content.many,
      types: content.types,
    }),
  );
}
export async function shapeHash(scope: string, schema: Data, content: Content) {
  const key = sceneSignature(scope, schema, content);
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
