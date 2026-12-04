import {
  checkedScene,
  sceneKey,
  maxUtilityPageSize,
  validPageSize,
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
  return sceneKey(a) === sceneKey(b);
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
  capabilities: UtilityCapabilities,
): Scene | undefined {
  const parts = current.parts ?? [
    { type: model.many ? "records" : "summary", fields: current.fields },
  ];
  const variants: Scene[] = [];
  const add = (s: Scene) => {
    const checked = checkedScene(s, model.fields);
    if (checked && !sceneEquals(current, checked) && !rejected.some((r) => sceneEquals(r, checked)))
      variants.push(checked);
  };
  if (choices) {
    const grid = choiceLayout(current) !== "grid";
    add({
      ...current,
      parts: choiceParts(current, grid),
      ...(grid && current.layout?.rowDividers === "line"
        ? { layout: { ...current.layout, rowDividers: "none" } }
        : {}),
    });
    if (
      !capabilities.deck &&
      (capabilities.controls || capabilities.pagination)
    )
      add({
        ...current,
        layout: {
          ...current.layout,
          actionPlacement:
            current.layout?.actionPlacement === "above" ? "below" : "above",
        },
      });
  }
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
export interface UtilityCapabilities {
  viewLabel?: string;
  deck?: boolean;
  pagination?: boolean;
  controls?: boolean;
}
const pageWords =
  "zero one two three four five six seven eight nine ten eleven twelve".split(
    " ",
  );
function requestedPageSize(clause: string): number | undefined {
  const match =
    /^(?:(?:show me|show|use|display|give me|paginate|limit to) )?(\w+)(?: (?:items?|apps?|records?|choices?|results?|rows?))? (?:per (?:page|batch)|on (?:each|a) page|at a time)$/.exec(
      clause,
    ) ??
    /^(?:(?:set|use|change) (?:the |a )?)?(?:page|batch) size (?:of |to )?(\w+)$/.exec(
      clause,
    ) ??
    /^(?:paginate |show (?:these |them )?)?(?:in )?(?:batches|pages|groups) of (\w+)$/.exec(
      clause,
    );
  if (!match) return undefined;
  return /^\d+$/.test(match[1]!)
    ? Number(match[1]!)
    : pageWords.indexOf(match[1]!);
}
function actionPlacement(clause: string) {
  const position =
    /^(?:(?:put|place|move|show|keep|display) )?(?:the )?(?:(?:action|navigation|pagination|work) )?(?:actions?|buttons?|controls?|pager|pagination)(?: (?:to|at|on))? (?:the )?(above|before|top|below|after|bottom|first|last)(?: (?:of )?(?:the )?(?:list|content|choices|results|items|grid|page))?$/.exec(
      clause,
    );
  if (!position) return;
  return ["above", "before", "top", "first"].includes(position[1]!)
    ? "above"
    : "below";
}
// A user can delegate the layout choice. A named subject must still refer
// to the visible view, and any additional constraints are parsed separately.
function delegatesLayout(clause: string, viewLabel = ""): boolean {
  const [request = "", subject] = clause.split(/ (?:for|of) (.+)$/, 2);
  const label = normalize(viewLabel);
  if (subject) {
    const allowed = [
      "me", "this", "this view", "this screen", "this data", "these results",
      label, label.replace(/^available /, ""),
    ];
    if (!allowed.includes(subject.replace(/^(?:the|my) /, ""))) return false;
  }
  const instruction = request
    .replace(/^(?:(?:just|please) )+/, "")
    .replace(
      /^(?:choose|select|pick|try|use|show|give|make|generate|regenerate|create|suggest|offer|switch to)(?: me| us)? /,
      "",
    );
  if (
    ["something else", "something different", "surprise me", "you choose", "you decide", "you pick"].includes(instruction) ||
    (subject === "me" && ["choose", "decide", "pick"].includes(instruction))
  ) return true;
  return /^(?:(?:an? |the |some )?(?:different|other|alternative|alternate|new)|another) (?:view|layout|arrangement|presentation|visual)$/.test(instruction);
}
export function revise(
  action: FeedbackAction,
  raw: string,
  current: Scene,
  model: Content,
  rejected: Scene[],
  choices = false,
  capabilities: UtilityCapabilities = {},
): Revision {
  const trimmed = raw.trim();
  if (!trimmed) {
    if (action === "like") return {};
    return {
      replacement: alternative(current, model, rejected, choices, capabilities),
    };
  }
  const clauses = trimmed
    .toLowerCase()
    .replace(/(?:^|\s)[-−](?=\d)/g, " negative")
    .replace(/(\d)\.(?=\d)/g, "$1point")
    .replace(/\bsave and cancel(?: buttons?| actions?)?\b/g, "work controls")
    .replace(/^i(?: would)? (?:like|want|prefer) (?!to )/, "")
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
  const instructions = action === "regenerate"
    ? clauses.filter((clause) => !delegatesLayout(clause, capabilities.viewLabel))
    : clauses;
  const delegated = action === "regenerate" && (!clauses.length || instructions.length < clauses.length);
  const base = delegated
    ? alternative(current, model, rejected, choices, capabilities)
    : current;
  if (!base || (delegated && !instructions.length)) return { replacement: base };
  const next: Scene = {
    ...base,
    fields: [...base.fields],
    parts: [
      ...(base.parts ?? [
        { type: model.many ? "records" : "summary", fields: base.fields },
      ]),
    ],
    layout: { ...base.layout },
  };
  let prefersWhitespace = false;
  let remarks = 0;
  let explicitGrid = false;
  let requestedLines = false;
  for (const clause of instructions) {
    if (
      (/\b(?:colors?|colours?|recolou?r|palette|typography|typefaces?|fonts?|text size|font size|text colour|text color)\b/.test(
        clause,
      ) ||
        /(?:^| )(?:red|green|blue|purple|yellow|pink|orange|black|white|gray|grey|serif|bold|italic|monospace)(?: |$)/.test(
          clause,
        ) ||
        /#[0-9a-f]{3,8}\b/i.test(trimmed)) &&
      !/^(?:group|cluster|organize) .*?by |^(?:group|cluster|organize) by /.test(
        clause,
      ) &&
      (action === "regenerate" ||
        asksForLayoutChange(clause) ||
        /^(?:colou?r|recolou?r|fonts?|typography|typeface|palette)\b/.test(
          clause,
        ))
    ) {
      return {
        problem:
          "Meli keeps its palette and typography. You can change the layout, spacing, or grouping.",
      };
    }
    if (choices) {
      const placement = actionPlacement(clause);
      if (placement) {
        if (capabilities.deck && placement === "above")
          return {
            problem:
              "Work controls stay below the choices. You can change the list, grid, or page size.",
          };
        if (!capabilities.controls && !capabilities.pagination)
          return {
            problem: "There are no work controls to move in this view.",
          };
        next.layout!.actionPlacement = placement;
        continue;
      }
      const pageSize = requestedPageSize(clause);
      if (pageSize !== undefined) {
        if (!capabilities.pagination)
          return { problem: "This view has no paged collection." };
        if (!validPageSize(pageSize))
          return {
            problem: "Choose a page size from 1 to " + maxUtilityPageSize + ".",
          };
        next.layout!.pageSize = pageSize;
        continue;
      }
      const layout =
        /^(?:(?:use|show|make|display|switch to|change to) )?(?:a |the |as a |as )?(?:(?:card|tile) )?(grid|tiles|cards|stack|list|stacked rows|vertical list|vertical stack|single column)(?: layout| view| of (?:cards|choices))?$/.exec(
          clause,
        );
      if (layout) {
        explicitGrid = ["grid", "tiles", "cards"].includes(layout[1]!);
        next.parts = choiceParts(next, explicitGrid);
        if (explicitGrid && next.layout!.rowDividers === "line")
          next.layout!.rowDividers = "none";
        continue;
      }
    }
    const separator =
      /\b(?:dividers?|separators?|horizontal (?:rules?|lines?)|row (?:rules?|lines?)|lines?)\b/.test(
        clause,
      );
    if (
      separator &&
      /\b(?:too many|too much|fewer|less|no|without|remove|reduce|hide|get rid of|drop|lose|dislike|don t like|do not like|don t want|do not want)\b/.test(
        clause,
      )
    ) {
      if (!model.many)
        return { problem: "Row dividers need a list of records." };
      next.layout!.rowDividers = "none";
      if (choices || current.layout?.rowDividers === "line") {
        requestedLines = false;
        continue;
      }
      prefersWhitespace = true;
      next.layout!.sectionGap = "wide";
      next.layout!.rowDensity = "normal";
      continue;
    }
    if (
      separator &&
      /^(?:(?:show|add|enable|use|include|draw|keep|bring back|restore) )?(?:(?:a|the|some|subtle|thin) )?(?:(?:list|row|horizontal) )?(?:dividers?|separators?|lines?|rules?)(?: (?:between|on|to|in|for) (?:the |each |my )?(?:rows?|items?|list|records?|choices?))?$/.test(
        clause,
      )
    ) {
      if (!model.many)
        return { problem: "Row dividers need a list of records." };
      next.layout!.rowDividers = "line";
      if (choices) next.parts = choiceParts(next, false);
      else if (
        !next.parts!.some((p) => p.type === "records" || p.type === "summary")
      )
        next.parts!.push({ type: "records", fields: next.fields });
      requestedLines = true;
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
        ? "Try a grid, a list with dividers, or a grouping field."
        : "I can apply a grouping field, diagram/list order, section spacing, or compact rows. Try “diagram first, group by role”.",
    };
  }
  if (remarks === clauses.length && action !== "regenerate") {
    return action === "like"
      ? {}
      : {
          replacement: alternative(
            current,
            model,
            rejected,
            choices,
            capabilities,
          ),
        };
  }
  if (requestedLines && explicitGrid)
    return {
      problem:
        "Row dividers need a list. Choose a list with dividers or a card grid.",
    };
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
