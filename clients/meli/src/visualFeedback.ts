import { checkedScene, sceneKey, type Content, type Scene } from "./scene";
import { groupable, relationship } from "./relationships";

export type FeedbackAction = "like" | "dislike" | "regenerate";
export const feedbackName: Record<FeedbackAction, string> = {
  like: "Like",
  dislike: "Dislike",
  regenerate: "Regenerate",
};

export interface UtilityCapabilities {
  viewLabel?: string;
  deck?: boolean;
  pagination?: boolean;
  controls?: boolean;
  segmented?: boolean;
  selectable?: boolean;
  choiceIcons?: boolean;
  iconOnlySegments?: boolean;
}

export function choicePart(scene: Scene | null) {
  return scene?.parts?.find(
    (part) =>
      part.type === "records" ||
      part.type === "summary" ||
      part.type === "segmented",
  );
}

export function choiceLayout(scene: Scene | null) {
  const choices = choicePart(scene);
  if (choices?.type === "segmented") return "segmented";
  return choices?.type === "summary" ? "grid" : "stack";
}

export function sceneEquals(a: Scene, b: Scene) {
  return sceneKey(a) === sceneKey(b);
}

// The provider needs available fields and presentation capabilities, not row
// values, labels drawn from records, account IDs, callbacks, or credentials.
export function generationContext(
  model: Content,
  choices: boolean,
  caps: UtilityCapabilities = {},
) {
  const types = [
    "string",
    "boolean",
    "number",
    "integer",
    "object",
    "array",
    "null",
  ];
  return {
    view: (caps.viewLabel || "Results").slice(0, 120),
    many: model.many,
    choices,
    deck: !!caps.deck,
    pagination: !!caps.pagination,
    controls: !!caps.controls,
    ...(choices && model.many && caps.segmented ? { segmented: true } : {}),
    ...(choices && model.many && caps.selectable ? { selectable: true } : {}),
    ...(choices && model.many && caps.choiceIcons ? { choiceIcons: true } : {}),
    ...(choices && model.many && caps.segmented && caps.choiceIcons && caps.iconOnlySegments
      ? { iconOnlySegments: true } : {}),
    fields: model.fields.map((name) => ({
      name,
      type: types.includes(model.types[name] ?? "")
        ? model.types[name]
        : "unknown",
      groupable: groupable(model, name),
    })),
    ...(model.relation ? { relationship: model.relation.field } : {}),
  };
}

// Model output is data. Only a descriptor which this particular surface can
// render may replace the current scene. The server checks the same boundary.
export function generatedScene(
  raw: unknown,
  current: Scene,
  model: Content,
  choices: boolean,
  caps: UtilityCapabilities = {},
  rejected: Scene[] = [],
): Scene | null {
  const next = checkedScene(
    raw,
    model.fields,
    choices && model.many && !!caps.segmented,
  );
  if (
    !next ||
    next.kind !== current.kind ||
    next.accent !== current.accent ||
    !next.parts?.length ||
    sceneEquals(next, current) ||
    rejected.some((scene) => sceneEquals(scene, next))
  )
    return null;
  const layout = next.layout;
  if (layout?.groupBy && !groupable(model, layout.groupBy)) return null;
  if (layout?.pageSize && !caps.pagination) return null;
  if (layout?.actionPlacement === "above" && (!caps.controls || caps.deck))
    return null;
  const parts = new Set(next.parts.map((p) => p.type));
  if (layout?.selectionIndicator && layout.selectionIndicator !== "circle" &&
      !parts.has("segmented") && !(choices && caps.selectable)) return null;
  if (layout?.choiceIcons && layout.choiceIcons !== "auto" && !(choices && caps.choiceIcons)) return null;
  if (layout?.choiceIcons === "only" && !caps.iconOnlySegments) return null;
  if (
    parts.size !== next.parts.length ||
    next.parts.some((p) => !p.fields.length)
  )
    return null;
  if (
    choices &&
    Number(parts.has("records")) +
      Number(parts.has("summary")) +
      Number(parts.has("segmented")) !==
      1
  )
    return null;
  if (
    model.many &&
    parts.has("summary") &&
    !parts.has("records") &&
    layout?.rowDividers === "line"
  )
    return null;
  for (const part of next.parts) {
    if (
      choices &&
      !["summary", "records", "segmented", "diagram"].includes(part.type)
    )
      return null;
    if (part.type === "records" && !model.many) return null;
    if (
      part.type === "metrics" &&
      part.fields.some(
        (f) => !["number", "integer"].includes(model.types[f] ?? ""),
      )
    )
      return null;
    if (
      part.type === "relations" &&
      part.fields.some(
        (f) => !["object", "array"].includes(model.types[f] ?? ""),
      )
    )
      return null;
    if (
      part.type === "status" &&
      part.fields.some(
        (f) => !["status", "state", "phase"].includes(f.toLowerCase()),
      )
    )
      return null;
    if (
      part.type === "diagram" &&
      !relationship(model, part.fields, layout?.groupBy)
    )
      return null;
  }
  return next;
}
