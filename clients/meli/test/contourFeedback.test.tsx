import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { webcrypto } from "node:crypto";
import { Result } from "../src/Result";
import { layoutChoiceDeck } from "../src/choiceDeck";
import type { CanvasPosition, Place } from "../src/navigation";
import type { CanvasView } from "../src/Canvas";
let rendered: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    rendered = view;
    return null;
  },
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
import { checkedScene, compose, contentOf } from "../src/scene";
import { groupRows, relationship } from "../src/relationships";
import { InputHint } from "../src/problems";
import { diagramGeometry } from "../src/diagram";

const people = contentOf({
  name: "Northwind",
  location: "Phoenix",
  people: [
    { name: "Rina", role: "Owner", team: "East" },
    { name: "Jules", role: "Operator", team: "West" },
    { name: "Oli", role: "Operator", team: "West" },
  ],
});
const shown = compose(people)!;

describe("composed relationships and submitted visual preferences", () => {
  it("places real relationships before the list without losing parent metadata", () => {
    expect(shown.parts?.slice(0, 2).map((p) => p.type)).toEqual([
      "diagram",
      "records",
    ]);
    expect(people.relation?.parent).toEqual({
      name: "Northwind",
      location: "Phoenix",
    });
    const graph = relationship(people, shown.fields)!;
    expect(graph.label).toBe("Northwind");
    expect(graph.branches.map((b) => [b.label, b.records.length])).toEqual([
      ["Operator", 2],
      ["Owner", 1],
    ]);
  });
  it("recognizes an unknown schema's declared enum and deduplicates multi-group membership", () => {
    const model = contentOf(
      [
        { name: "Vega", band: "IR" },
        { name: "Sol", band: "UV" },
      ],
      {
        type: "array",
        items: { properties: { band: { type: "string", enum: ["IR", "UV"] } } },
      },
    );
    expect(relationship(model, model.fields)?.field).toBe("band");
    expect(
      groupRows(
        [
          { name: "A", tags: ["red", "red", "blue"] },
          { name: "B", tags: [] },
        ],
        "tags",
      ).map((b) => [b.label, b.records.length]),
    ).toEqual([
      ["blue", 1],
      ["red", 1],
      ["Unassigned", 1],
    ]);
  });
  it("rejects theme overrides and out-of-range scene properties", () => {
    for (const field of [
      { color: "red" },
      { font: "sans" },
      { callback: "save" },
      { pageSize: 0 },
      { pageSize: 25 },
      { pageSize: 3.5 },
      { actionPlacement: "header" },
      { rowDividers: "pink" },
    ]) {
      expect(
        checkedScene({ ...shown, layout: field }, people.fields),
      ).toBeNull();
    }
    expect(
      checkedScene({ ...shown, style: { color: "red" } }, people.fields),
    ).toBeNull();
    expect(
      checkedScene(
        {
          ...shown,
          parts: [{ type: "records", fields: shown.fields, font: "serif" }],
        },
        people.fields,
      ),
    ).toBeNull();
  });
  it.each([275, 350, 520, 720, 950])(
    "keeps six branch targets usable within %i CSS pixels",
    (width) => {
      const graph = diagramGeometry(width, 6);
      for (const box of graph.branches) {
        expect(box.x).toBeGreaterThanOrEqual(0);
        expect(box.w).toBeGreaterThan(44);
        expect(box.h).toBeGreaterThanOrEqual(44);
        expect(box.x + box.w).toBeLessThanOrEqual(width);
        expect(box.y + box.h).toBeLessThan(graph.height);
      }
    },
  );
});

it("keeps one collection heading above generated records across page turns", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const rows = Array.from({ length: 21 }, (_, i) => ({
    name: "Machine " + (i + 1),
  }));
  render(
    <Result
      request={async () => ({})}
      open={() => {}}
      place={{
        type: "result",
        app: "fleet",
        tool: "machines",
        path: "root",
        label: "Machines",
        schema: {},
        data: rows,
      }}
      view={{ key: "machines", heading: "" }}
    />,
  );
  await waitFor(() =>
    expect(rendered.feedbackActions?.[0]?.disabled).toBe(false),
  );
  const context = {
    save() {},
    restore() {},
    measureText: (s: string) => ({ width: s.length * 7 }),
  } as unknown as CanvasRenderingContext2D;
  const frame = () =>
    layoutChoiceDeck(
      context,
      rendered.deck!,
      { x: 20, y: 100, w: 350, h: 380 },
      (_, text) => [text],
      3,
    );
  const first = frame();
  expect(rendered.entries).toBeUndefined();
  expect(first.heading.label).toBe("Records");
  expect(first.heading.detail).toMatch(/^1–\d+ of 21$/);
  const parts = rendered.deck!.sections;
  const ids: string[] = [];
  for (const start of first.starts) {
    act(() => rendered.deck!.selectStart(start));
    const page = frame();
    expect(page.headerY).toBe(first.headerY);
    expect(page.heading.label).toBe("Records");
    expect(rendered.deck!.sections).toBe(parts);
    ids.push(...page.layout.cards.map((card) => card.item.title));
  }
  expect(ids).toEqual(rows.map((row) => row.name));
});

it("keeps authored record and status names intact while metrics and counts occupy subtitles", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const devices = [
    { name: "North · Lab", temperature: 12, status: "Ready · verified" },
    { name: "South", temperature: 18, status: "Ready · verified" },
    { name: "West", temperature: 15, status: "Idle" },
  ];
  const scene = {
    ...compose(contentOf(devices))!,
    parts: [
      { type: "metrics", fields: ["temperature"] },
      { type: "status", fields: ["status"] },
      { type: "records", fields: ["name", "status"] },
    ],
  };
  const open = vi.fn();
  render(<Result
    request={async () => ({ default: scene })}
    open={open}
    place={{ type: "result", app: "fleet", tool: "devices", path: "root",
      label: "Devices · test lab", schema: {}, data: devices }}
    view={{ key: "device-results", heading: "" }}
  />);
  await waitFor(() => expect(rendered.deck!.sections!.some(section => section.noun === "Metrics")).toBe(true));
  function items(noun: string) {
    const section = rendered.deck!.sections!.find(section => section.noun === noun);
    if (!section || !("choices" in section)) throw new Error("Missing result section " + noun);
    return section.choices.items;
  }
  expect(rendered.heading).toBe("Devices · test lab");
  expect(items("Metrics")[0]).toMatchObject({ title: "Temperature", detail: "12 – 18 · 3 values" });
  expect(items("Status").map(({ title, detail }) => [title, detail])).toEqual([
    ["Ready · verified", "Status · 2 records"], ["Idle", "Status · 1 record"],
  ]);
  const row = items("Records").find(row => row.title === "North · Lab")!;
  expect(row.detail).toContain("Status · Ready · verified");
  act(() => row.action!());
  expect(open).toHaveBeenCalledWith(expect.objectContaining({ label: "North · Lab", data: devices[0] }));
});

it("queues feedback, preserves canceled and invalid edits, and saves one atomic revision on submit", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const result = {
    ...shown,
    layout: { groupBy: "team", rowDensity: "compact", rowDividers: "line" },
  };
  const design = vi
    .fn()
    .mockRejectedValueOnce(
      Object.assign(new InputHint("No groupable field called missing."), {
        status: 422,
      }),
    )
    .mockResolvedValue({ scene: result });
  const request = vi.fn(async (_path: string, method: string, body?: unknown) =>
    _path.endsWith("/usage") ? {} :
    _path.endsWith("/preview") ? { instruction: (body as {instruction:string}).instruction,
      eligible:true, reply:"Ready to generate a different layout for this view." } :
    method === "GET" ? { scene: shown, rejected: [] } : design(),
  );
  render(
    <Result
      request={request}
      open={() => {}}
      place={{
        type: "result",
        app: "unknown",
        tool: "people",
        path: "root",
        label: "Northwind",
        schema: {},
        data: { name: "Northwind", people: people.rows },
      }}
      view={{ key: "example", heading: "" }}
    />,
  );
  await waitFor(() =>
    expect(rendered.feedbackActions?.find((a) => a.glyph === "regenerate")?.disabled).toBe(false),
  );
  const post = () => request.mock.calls.filter((call) => call[0].endsWith("/regenerate"));
  act(() => rendered.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
  expect(rendered.command?.label).toBe("Regenerate");
  expect(post()).toHaveLength(0);
  act(() => rendered.command!.cancel());
  expect(post()).toHaveLength(0);
  act(() => rendered.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
  await act(async () => rendered.command!.submit("Try a list"));
  const stop = rendered.deck!.trail!.groups[1]!.id;
  await act(async () => rendered.deck!.controls.find(a => a.label === "Cancel")!.invoke());
  expect(rendered.deck!.notice).toBe("Canceled");
  expect(rendered.deck!.conversation?.request).toBe("Try a list");
  expect(rendered.deck!.controls).toEqual([]);
  act(() => rendered.deck!.trail!.groups[0]!.open());
  act(() => rendered.deck!.trail!.groups.find(group => group.id === stop)!.open());
  expect(rendered.deck!.notice).toBe("Canceled");
  expect(request.mock.calls.filter(([path])=>path.endsWith("/cancel") || path.endsWith("/regenerate"))).toEqual([]);
  act(() => rendered.deck!.trail!.groups[0]!.open());
  act(() => rendered.feedbackActions!.find((a) => a.glyph === "regenerate")!.invoke());
  await act(async () => rendered.command!.submit("group by missing"));
  await act(async () => rendered.deck!.controls.find(a => a.label === "Generate layout")!.invoke());
  expect(rendered.deck?.progress?.message).toMatch(/no groupable/i);
  expect(rendered.command).toBeUndefined();
  expect(rendered.deck?.notice).toBeUndefined();
  act(() =>
    rendered.deck!.controls.find((a) => a.label === "Revise request")!.invoke(),
  );
  expect(post()).toHaveLength(1);
  await act(async () =>
    rendered.command!.submit("group by team, compact rows and show dividers"),
  );
  await act(async () => rendered.deck!.controls.find(a => a.label === "Generate layout")!.invoke());
  expect(post()).toHaveLength(2);
  expect(post()[1]).toEqual([
    expect.stringMatching(/\/regenerate$/),
    "POST",
    expect.objectContaining({
      provider: "kimi-code",
      scene: shown,
      instruction: "group by team, compact rows and show dividers",
      context: expect.objectContaining({
        view: "people",
        relationship: "people",
      }),
    }),
    expect.any(AbortSignal),
  ]);
  expect(JSON.stringify(post())).not.toMatch(/Northwind|Phoenix|Rina|West/);
  expect(rendered.command).toBeUndefined();
  const sections = rendered.deck!.sections!;
  expect(sections[0]?.noun).toContain("Team");
  const records = sections.find(
    (part) => "choices" in part && part.noun === "People",
  );
  expect(records && "choices" in records && records.choices.dividers).toBe(
    "line",
  );
  expect(
    records &&
      "choices" in records &&
      records.choices.items.map((item) => item.group),
  ).toEqual(["West", "West", "East"]);
});

it("restores only the original result's fitted offset on back, and starts a new drill at its first group", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const position: CanvasPosition = {};
  const place: Extract<Place, { type: "result" }> = {
    type: "result",
    app: "fleet",
    tool: "people",
    path: "root",
    label: "People",
    schema: {},
    data: Array.from({ length: 50 }, (_, i) => ({ name: "Person " + i })),
  };
  const open = vi.fn();
  const request = async () => ({});
  const mount = (entry: typeof place, point: CanvasPosition) =>
    render(
      <Result
        request={request}
        place={entry}
        open={open}
        view={{ key: entry.path, heading: "", position: point }}
      />,
    );
  const initial = mount(place, position);
  await waitFor(() =>
    expect(rendered.feedbackActions?.[0]?.disabled).toBe(false),
  );
  act(() => rendered.deck!.selectStart(17));
  const section = rendered.deck!.sections![0]!;
  if (!("choices" in section)) throw new Error("Expected a record collection");
  act(() => section.choices.items[17]!.action!());
  expect(position).toMatchObject({ resultOffset: 17, visuals: { scope: "people/root", request } });
  initial.unmount();
  const drill = mount(open.mock.calls[0]![0], {});
  await waitFor(() =>
    expect(rendered.feedbackActions?.[0]?.disabled).toBe(false),
  );
  expect(rendered.deck!.start).toBe(0);
  drill.unmount();
  mount(place, position);
  await waitFor(() =>
    expect(rendered.feedbackActions?.[0]?.disabled).toBe(false),
  );
  expect(rendered.deck!.start).toBe(17);
});
