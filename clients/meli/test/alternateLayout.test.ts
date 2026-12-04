import { expect, it } from "vitest";
import { checkedScene, compose, contentOf, sceneKey, type Scene } from "../src/scene";
import { generatedScene, generationContext } from "../src/visualFeedback";

const settings = contentOf([
  { name: "Follow device", category: "Appearance" },
  { name: "Workspace settings", category: "Workspace" },
]);
const current: Scene = {
  version: 1,
  kind: "collection",
  fields: settings.fields,
  accent: "blue",
  parts: [{ type: "summary", fields: settings.fields }],
};
const list: Scene = {
  ...current,
  parts: [{ type: "records", fields: settings.fields }],
};
const caps = {
  deck: true,
  pagination: true,
  controls: true,
  viewLabel: "Settings",
};

it("describes permissible structure to the provider without sending record values", () => {
  const context = generationContext(settings, true, caps);
  expect(context).toMatchObject({
    view: "Settings",
    many: true,
    choices: true,
    fields: [
      { name: "name", type: "string", groupable: false },
      { name: "category", type: "string", groupable: true },
    ],
  });
  expect(JSON.stringify(context)).not.toMatch(
    /Workspace|Follow device|Appearance/,
  );
});

it("accepts structured output and rejects unavailable fields, theme overrides and unfit controls", () => {
  const accept = (s: unknown) =>
    generatedScene(s, current, settings, true, caps);
  expect(accept(list)).toEqual(list);
  for (const candidate of [
    current,
    { ...list, fields: ["salary"] },
    { ...list, accent: "amber" },
    { ...list, layout: { groupBy: "name" } },
    { ...list, layout: { style: "anything" } },
    { ...list, layout: { actionPlacement: "above" } },
    { ...list, layout: { pageSize: 36 } },
    { ...list, parts: [{ type: "metrics", fields: ["name"] }] },
  ])
    expect(accept(candidate)).toBeNull();
  expect(
    generatedScene(list, current, settings, true, caps, [list]),
  ).toBeNull();
});

it("admits a segmented scene only for a declared set of mutually exclusive choices", () => {
  const part = { type: "segmented" as const, fields: ["name"] };
  const options = { ...current, parts: [part] };
  const canSegment = { ...caps, segmented: true };
  expect(generatedScene(options, current, settings, true, canSegment)).toEqual(
    options,
  );
  expect(generationContext(settings, true, canSegment).segmented).toBe(true);
  expect(
    generatedScene(options, current, settings, false, canSegment),
  ).toBeNull();
  expect(generatedScene(options, current, settings, true, caps)).toBeNull();
  expect(checkedScene(current, settings.fields)).toEqual(current);
  expect(checkedScene(list, settings.fields)).toEqual(list);
  expect(compose(settings, [], options)?.parts).not.toEqual(options.parts);
  expect(compose({ ...settings, segmented: true }, [], options)).toEqual(
    options,
  );
  for (const invalid of [
    { ...options, parts: [part, { type: "records", fields: ["name"] }] },
    { ...options, layout: { pageSize: 2 } },
    { ...options, layout: { rowDividers: "line" } },
  ])
    expect(checkedScene(invalid, settings.fields, true)).toBeNull();
});

it("distinguishes marker, divider and icon choices without duplicating older saved layouts", () => {
  const supported = {...caps, selectable: true, choiceIcons: true};
  const keys = new Set<string>();
  for (const selectionIndicator of ["circle", "check", "highlight"] as const) {
    for (const rowDividers of ["line", "none"] as const) {
      for (const choiceIcons of ["hide", "show"] as const) {
        const candidate = {...list, layout: {selectionIndicator, rowDividers, choiceIcons}};
        expect(generatedScene(candidate, current, settings, true, supported)).toEqual(candidate);
        keys.add(sceneKey(candidate));
      }
    }
  }
  expect(keys.size).toBe(12);
  const legacy = sceneKey(list);
  expect(keys.has(legacy)).toBe(true);
  expect(sceneKey({...list, layout:{selectionIndicator:"circle", choiceIcons:"auto"}})).toBe(legacy);
  const highlighted = {...list, layout:{selectionIndicator:"highlight" as const}};
  expect(generatedScene(highlighted, current, settings, true, caps)).toBeNull();
  expect(generatedScene(highlighted, current, settings, true, supported, [highlighted])).toBeNull();
  expect(generatedScene({...list, layout:{choiceIcons:"show"}}, current, settings, true, caps)).toBeNull();
  expect(checkedScene({...list, layout:{selectionIndicator:"custom"}}, settings.fields)).toBeNull();
  expect(checkedScene({...list, layout:{choiceIcons:["sun"]}}, settings.fields)).toBeNull();
  expect(checkedScene({...list, kind:"detail", layout:{choiceIcons:"show"}}, settings.fields)).toBeNull();
  expect(generatedScene({...current, layout:{rowDividers:"line"}}, list, settings, true, supported)).toBeNull();
});

it("offers icon-only segments only when the host can identify every option by its icon", () => {
  const segments: Scene = {...current, parts:[{type:"segmented", fields:["name"]}]};
  const supported = {...caps, segmented:true, selectable:true, choiceIcons:true, iconOnlySegments:true};
  const keys = new Set<string>();
  for (const choiceIcons of ["auto", "show", "hide", "only"] as const) {
    const candidate = {...segments, layout:{choiceIcons}};
    expect(generatedScene(candidate, current, settings, true, supported)).toEqual(candidate);
    keys.add(sceneKey(candidate));
  }
  expect(keys.size).toBe(4);
  expect(keys.has(sceneKey(segments))).toBe(true);
  const only = {...segments, layout:{choiceIcons:"only"}};
  expect(generatedScene(only, current, settings, true, {...supported, iconOnlySegments:false})).toBeNull();
  expect(generatedScene(only, current, settings, false, supported)).toBeNull();
  expect(checkedScene({...list, layout:only.layout}, settings.fields, true)).toBeNull();
  expect(checkedScene({...segments, layout:{selectionIndicator:"check"}}, settings.fields, true)).toBeNull();
  expect(generationContext(settings, true, supported)).toMatchObject({
    segmented:true, selectable:true, choiceIcons:true, iconOnlySegments:true,
  });
  expect(JSON.stringify(generationContext(settings, true, supported))).not.toMatch(/sun|moon|device|workspace/i);
  expect(generationContext(settings, true, {...supported, segmented:false})).not.toHaveProperty("iconOnlySegments");
});
