import {
  checkedScene,
  title,
  type Scene,
  type Content,
  type Part,
} from "./scene";
import { groupable, relationship } from "./relationships";
export type FeedbackAction = "like" | "dislike" | "regenerate";
export const feedbackName: Record<FeedbackAction, string> = {
  like: "Like",
  dislike: "Dislike",
  regenerate: "Regenerate",
};
export interface Revision {
  replacement?: Scene;
  problem?: string;
}
const normalize = (s: string) =>
  s
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
function asksForLayoutChange(clause: string) {
  const instruction = clause.replace(
    /^(?:i want|i need|i prefer|i would like|let s|try|instead) /,
    "",
  );
  if (
    /^(?:use|show|draw|display|change|switch|render|make|add|remove|hide|reorder|sort|move|put|group|cluster|organize|animate|create|replace|arrange|place|turn|increase|decrease|resize|align)\b/.test(
      instruction,
    )
  )
    return true;
  // “Pie chart” requests a representation; “the grid is easy to read”
  // describes the one already on screen.
  return /^(?:only )?(?:a |an |the )?(?:(?:pie |bar |line |scatter )?(?:chart|graph)|diagram|table|grid|list|stack|cards?)(?:$| (?:only|first|last|above|below|instead|layout|view)\b)/.test(
    instruction,
  );
}
const order = (parts: Part[], type: Part["type"]) => [
  ...parts.filter((p) => p.type === type),
  ...parts.filter((p) => p.type !== type),
];
export function sceneEquals(a: Scene, b: Scene) {
  return (
    JSON.stringify([
      a.version,
      a.kind,
      a.fields,
      a.accent,
      a.parts?.map((p) => [p.type, p.fields]),
      a.layout?.groupBy ?? "",
      a.layout?.sectionGap ?? "normal",
      a.layout?.rowDensity ?? "normal",
    ]) ===
    JSON.stringify([
      b.version,
      b.kind,
      b.fields,
      b.accent,
      b.parts?.map((p) => [p.type, p.fields]),
      b.layout?.groupBy ?? "",
      b.layout?.sectionGap ?? "normal",
      b.layout?.rowDensity ?? "normal",
    ])
  );
}
export function choiceLayout(scene: Scene | null) {
  return scene?.parts?.find(
    (part) => part.type === "records" || part.type === "summary",
  )?.type === "summary"
    ? "grid"
    : "stack";
}
function choiceParts(scene: Scene, grid: boolean): Part[] {
  const type = grid ? "summary" : "records";
  const parts = scene.parts ?? [];
  const first = parts.find((p) => p.type === "summary" || p.type === "records");
  if (!first) return [...parts, { type, fields: scene.fields }];
  return parts.flatMap((p): Part[] =>
    p === first
      ? [{ ...p, type }]
      : p.type === "records" || p.type === "summary"
        ? []
        : [p],
  );
}
function alternative(
  current: Scene,
  model: Content,
  rejected: Scene[],
  choices: boolean,
): Scene | undefined {
  const parts = current.parts ?? [
    { type: model.many ? "records" : "summary", fields: current.fields },
  ];
  const variants: Scene[] = [];
  const add = (s: Scene) => {
    if (!sceneEquals(current, s) && !rejected.some((r) => sceneEquals(r, s)))
      variants.push(s);
  };
  if (choices)
    add({
      ...current,
      parts: choiceParts(current, choiceLayout(current) !== "grid"),
    });
  if (
    parts.some((p) => p.type === "diagram") &&
    parts.some((p) => p.type === "records")
  ) {
    add({
      ...current,
      parts: order(parts, parts[0]?.type === "diagram" ? "records" : "diagram"),
    });
  } else if (
    relationship(model, current.fields) &&
    !parts.some((p) => p.type === "diagram")
  ) {
    add({
      ...current,
      parts: [{ type: "diagram", fields: current.fields }, ...parts].slice(
        0,
        8,
      ) as Part[],
    });
  }
  if (model.many)
    add({
      ...current,
      layout: {
        ...current.layout,
        rowDensity:
          current.layout?.rowDensity === "compact" ? "normal" : "compact",
      },
    });
  add({
    ...current,
    layout: {
      ...current.layout,
      sectionGap: current.layout?.sectionGap === "wide" ? "normal" : "wide",
    },
  });
  return variants[0];
}
export function revise(
  action: FeedbackAction,
  raw: string,
  current: Scene,
  model: Content,
  rejected: Scene[],
  choices = false,
): Revision {
  const trimmed = raw.trim();
  if (!trimmed) {
    if (action === "like") return {};
    return { replacement: alternative(current, model, rejected, choices) };
  }
  let next: Scene = {
    ...current,
    fields: [...current.fields],
    parts: [
      ...(current.parts ?? [
        { type: model.many ? "records" : "summary", fields: current.fields },
      ]),
    ],
    layout: { ...current.layout },
  };
  const clauses = trimmed
    .toLowerCase()
    .replace(
      /(?:between (?:the )?(?:diagram|graph) and (?:the )?(?:list|records)|between (?:the )?(?:list|records) and (?:the )?(?:diagram|graph))/g,
      "between sections",
    )
    .replace(
      /\b(?:please|could you|can you|i(?: would| d)? like(?: it)? to|i want(?: it)? to)\b/g,
      "",
    )
    .split(/[,;.\n]+|\s+(?:and(?: then)?|with)\s+/)
    .map(normalize)
    .filter(Boolean);
  let prefersWhitespace = false;
  let remarks = 0;
  for (const clause of clauses) {
    if (choices) {
      const layout =
        /^(?:(?:use|show|make|display|switch to|change to) )?(?:a |the |as a |as )?(?:(?:card|tile) )?(grid|tiles|cards|stack|list|stacked rows|vertical list|vertical stack|single column)(?: layout| view| of (?:cards|choices))?$/.exec(
          clause,
        );
      if (layout) {
        next.parts = choiceParts(
          next,
          ["grid", "tiles", "cards"].includes(layout[1]!),
        );
        continue;
      }
    }
    const separator =
      /\b(?:dividers?|separators?|horizontal (?:rules?|lines?)|row (?:rules?|lines?)|lines?)\b/.test(
        clause,
      );
    if (
      separator &&
      /\b(?:too many|too much|fewer|less|no|without|remove|reduce|hide|get rid of|drop|lose)\b/.test(
        clause,
      )
    ) {
      // Rows are separated typographically throughout the canvas. Preserve
      // the preference in the existing constrained grammar for saved scenes.
      prefersWhitespace = true;
      next.layout!.sectionGap = "wide";
      next.layout!.rowDensity = "normal";
      continue;
    }
    const group =
      /^(?:group|cluster|organize|group the (?:records|rows|list|people)) by (.+)$/.exec(
        clause,
      );
    if (group) {
      const field = model.fields.find(
        (k) => normalize(title(k)) === group[1] || normalize(k) === group[1],
      );
      if (!field || !groupable(model, field))
        return {
          problem:
            "This result has no groupable field called “" + group[1] + "”.",
        };
      if (!next.fields.includes(field)) {
        if (next.fields.length === 16) next.fields.pop();
        next.fields.push(field);
      }
      next.layout!.groupBy = field;
      if (
        !next.parts!.some(
          (p) => p.type === "records" || (choices && p.type === "summary"),
        )
      )
        next.parts!.push({ type: "records", fields: next.fields });
      continue;
    }
    if (
      /^(?:(?:add|use|give it|make it|leave) )?(?:more (?:space|spacing)|wider (?:spacing|gaps)|more breathing room|spacious|roomier|generous spacing)(?: between (?:sections|the diagram and the list))?$/.test(
        clause,
      )
    ) {
      next.layout!.sectionGap = "wide";
      continue;
    }
    if (/^(?:normal|less|tighter) (spacing|gaps)$/.test(clause)) {
      next.layout!.sectionGap = "normal";
      continue;
    }
    if (
      /^(?:use |make |show )?(?:(?:the )?(?:rows|list) (?:more )?(?:compact|dense)|(?:compact|dense|tighter) (?:rows|list))$/.test(
        clause,
      )
    ) {
      if (!model.many)
        return {
          problem:
            "Compact rows need a collection. This result is a single record.",
        };
      next.layout!.rowDensity = "compact";
      continue;
    }
    if (/^(?:normal|comfortable|roomy) rows$/.test(clause)) {
      next.layout!.rowDensity = "normal";
      continue;
    }
    if (
      /^(?:(?:show|put|move|place|use) )?(?:the )?(?:relationship )?diagram(?: first| on top| at the top| before (?:the )?(?:list|records)| above (?:the )?(?:list|records))?$/.test(
        clause,
      )
    ) {
      if (!relationship(model, next.fields, next.layout!.groupBy))
        return {
          problem:
            "A relationship diagram needs related records or a grouping field. This result has neither.",
        };
      if (!next.parts!.some((p) => p.type === "diagram"))
        next.parts!.unshift({ type: "diagram", fields: next.fields });
      next.parts = order(next.parts!, "diagram");
      continue;
    }
    if (
      /^(?:(?:put|place|move|show) )?(?:the )?(?:list|records)(?: first| on top| below (?:the )?diagram| above (?:the )?diagram)?$/.test(
        clause,
      )
    ) {
      if (!model.many)
        return {
          problem:
            "A record list needs a collection. This result is a single record.",
        };
      if (choices) next.parts = choiceParts(next, false);
      if (!next.parts!.some((p) => p.type === "records"))
        next.parts!.push({ type: "records", fields: next.fields });
      next.parts = order(
        next.parts!,
        clause.includes("below") ? "diagram" : "records",
      );
      continue;
    }
    if (
      /^(?:only (?:a |the )?list|list only|hide (?:the )?diagram)$/.test(clause)
    ) {
      if (!model.many)
        return { problem: "This result contains a single record." };
      next.parts = [{ type: "records", fields: next.fields }];
      continue;
    }
    // A vote can explain how the design feels. Keep validation for requests
    // that actually ask to change the visual, including unsupported charts.
    if (action !== "regenerate" && !asksForLayoutChange(clause)) {
      remarks++;
      continue;
    }
    return {
      problem: choices
        ? "Try a grid, a list, a grouping field, or more spacing."
        : "I can apply a grouping field, diagram/list order, section spacing, or compact rows. Try “diagram first, group by role”.",
    };
  }
  if (remarks === clauses.length && action !== "regenerate") {
    return action === "like"
      ? {}
      : { replacement: alternative(current, model, rejected, choices) };
  }
  const checked = checkedScene(next, model.fields);
  if (!checked)
    return {
      problem:
        "These choices do not fit this result’s available fields and sections.",
    };
  if (rejected.some((r) => sceneEquals(r, checked)))
    return {
      problem:
        "That layout was previously disliked. Choose another grouping, order or spacing.",
    };
  if (sceneEquals(checked, current)) {
    if (action === "like") return {};
    if (prefersWhitespace)
      return {
        problem:
          "This visual already uses whitespace between rows and generous spacing between groups.",
      };
    return {
      problem:
        "The current layout already uses these choices. Change a grouping, the order, or the spacing.",
    };
  }
  return { replacement: checked };
}
