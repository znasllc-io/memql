import { expect, it } from "vitest";
import { contentOf, type Scene } from "../src/scene";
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
