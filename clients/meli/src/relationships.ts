import type { Content, Data } from "./scene";
export interface Branch {
  label: string;
  records: Data[];
  samples: string[];
}
export interface Relationship {
  label: string;
  field?: string;
  branches: Branch[];
}
const object = (v: unknown): v is Data =>
  !!v && typeof v === "object" && !Array.isArray(v);
const display = (v: unknown): string | undefined => {
  if (typeof v === "string" && v.trim()) return v.trim();
  if (typeof v === "boolean" || typeof v === "number") return String(v);
  if (object(v)) {
    for (const k of ["displayName", "name", "label", "title", "id"])
      if (typeof v[k] === "string" && (v[k] as string).trim())
        return v[k] as string;
  }
};
const labelOf = (row: Data) => display(row);
const categorical =
  /(?:^|[ _-])(role|group|department|categor(?:y|ies)|type|status|state|team|parent|owner|client|account)s?(?:[ _-]?(?:id|name))?$/i;
const categoryName = (key: string) =>
  categorical.test(key.replace(/([a-z])([A-Z])/g, "$1 $2"));
export const categoricalField = (model: Content, key: string) =>
  categoryName(key) || !!model.categories?.includes(key);
const identifier =
  /^(?:id|name|title|label|description|statement|email|displayName)$|(?:Date|Time|At|Uuid)$/i;
function values(v: unknown): string[] {
  const list = Array.isArray(v) ? v : [v];
  return [
    ...new Set(
      list.map(display).filter((s): s is string => !!s && s.length <= 160),
    ),
  ];
}
export function groupable(model: Content, key: string) {
  if (!model.many || !model.fields.includes(key) || identifier.test(key))
    return false;
  const groups = new Set<string>();
  let assignments = 0;
  for (const row of model.rows) {
    for (const value of values(row[key])) {
      groups.add(value);
      assignments++;
    }
  }
  if (!groups.size) return false;
  // An arbitrary per-row identifier does not imply a meaningful membership.
  return (
    categoricalField(model, key) ||
    (["string", "boolean"].includes(model.types[key] ?? "") &&
      groups.size < assignments)
  );
}
export function membershipKey(model: Content, keys: string[]) {
  const known = keys.filter((k) => categoricalField(model, k));
  return [...known, ...keys.filter((k) => !known.includes(k))].find((k) =>
    groupable(model, k),
  );
}
export function groupRows(rows: Data[], field: string, preserveOrder = false): Branch[] {
  const groups = new Map<string, Branch>();
  for (const row of rows) {
    const names = values(row[field]);
    for (const value of names.length ? names : ["Unassigned"]) {
      let group = groups.get(value);
      if (!group) {
        group = { label: value, records: [], samples: [] };
        groups.set(value, group);
      }
      group.records.push(row);
      const label = labelOf(row);
      if (label && group.samples.length < 2) group.samples.push(label);
    }
  }
  const branches = [...groups.values()];
  if (preserveOrder) return branches;
  return branches.sort(
    (a, b) =>
      b.records.length - a.records.length || a.label.localeCompare(b.label),
  );
}
export function relationship(
  model: Content,
  keys: string[],
  groupBy?: string,
  sectionField?: string,
): Relationship | null {
  if (!model.rows.length) return null;
  const field =
    groupBy && groupable(model, groupBy) ? groupBy : membershipKey(model, keys);
  if (field) {
    const branches = groupRows(model.rows, field, field === sectionField);
    if (model.relation || groupBy || branches.length > 1)
      return { label: model.relation?.label ?? "", field, branches };
  }
  const nested = keys.filter((k) =>
    ["array", "object"].includes(model.types[k] ?? ""),
  );
  if (nested.length) {
    const branches = nested.flatMap((k) => {
      const rows = model.rows.flatMap((r) =>
        (Array.isArray(r[k]) ? r[k] : [r[k]]).filter(object),
      );
      return rows.length
        ? [
            {
              label: k,
              records: rows,
              samples: rows.slice(0, 2).flatMap((r) => labelOf(r) ?? []),
            },
          ]
        : [];
    });
    if (branches.length)
      return {
        label:
          model.relation?.label ??
          (model.rows.length === 1 ? (labelOf(model.rows[0]!) ?? "") : ""),
        branches,
      };
  }
  if (model.relation && model.rows.length) {
    return {
      label: model.relation.label,
      branches: [
        {
          label: model.relation.field,
          records: model.rows,
          samples: model.rows.slice(0, 2).flatMap((r) => labelOf(r) ?? []),
        },
      ],
    };
  }
  return null;
}
