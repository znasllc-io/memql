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
import { revise, sceneEquals } from "../src/visualFeedback";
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
  it("applies several layout instructions together and validates persisted results by current fields", () => {
    const next = revise(
      "regenerate",
      "Group by team, diagram first, more spacing between the diagram and the list, and compact rows",
      shown,
      people,
      [],
    ).replacement;
    expect(next?.layout).toEqual({
      groupBy: "team",
      sectionGap: "wide",
      rowDensity: "compact",
    });
    expect(next?.accent).toBe(shown.accent);
    expect(next?.parts?.[0]?.type).toBe("diagram");
    expect(checkedScene(next, people.fields)).toEqual(next);
    expect(
      checkedScene({ ...next, layout: { groupBy: "foreign" } }, people.fields),
    ).toBeNull();
  });
  it("rejects unsupported instructions and charts that cannot be derived from the content", () => {
    const single = contentOf({ version: "1.5", size: 100 }),
      spec = compose(single)!;
    expect(spec.parts?.some((p) => p.type === "diagram")).toBe(false);
    for (const note of [
      "list first",
      "diagram first",
      "compact rows",
      "group by role",
      "animate the metrics",
    ]) {
      expect(revise("regenerate", note, spec, single, []).problem).toBeTruthy();
    }
    expect(
      relationship(
        contentOf([
          { name: "A", size: 7 },
          { name: "B", size: 7 },
        ]),
        ["name", "size"],
      ),
    ).toBeNull();
  });
  it("accepts empty votes and finds new layouts without reusing declined ones", () => {
    expect(revise("like", "", shown, people, [])).toEqual({});
    const next = revise("regenerate", "", shown, people, []).replacement!;
    const another = revise("dislike", "", shown, people, [next]).replacement!;
    expect(sceneEquals(next, another)).toBe(false);
    expect(next.accent).toBe(shown.accent);
    expect(
      revise("like", "list first", shown, people, [next]).problem,
    ).toContain("previously disliked");
    const saved = checkedScene(
      JSON.parse(JSON.stringify(shown)),
      people.fields,
    )!;
    expect(compose(people, [saved], shown)).not.toEqual(shown);
  });
  it.each([
    "too many horizontal dividers",
    "use fewer lines",
    "no horizontal separators",
    "remove the row rules",
    "less lines",
  ])("remembers a preference for whitespace: %s", (note) => {
    const revised = revise("regenerate", note, shown, people, []);
    expect(revised.replacement?.layout).toMatchObject({
      sectionGap: "wide",
      rowDensity: "normal",
    });
    expect(revised.replacement?.parts).toEqual(shown.parts);
    expect(revised.replacement?.accent).toBe(shown.accent);
  });
  it.each(["I don't like dividers", "I dislike the row dividers"])(
    "removes visible list rules for ordinary feedback: %s",
    (text) => {
      const ruled = {
        ...shown,
        layout: { ...shown.layout, rowDividers: "line" as const },
      };
      for (const action of ["dislike", "regenerate"] as const)
        for (const choiceList of [true, false])
          expect(
            revise(action, text, ruled, people, [], choiceList).replacement
              ?.layout?.rowDividers,
          ).toBe("none");
    },
  );
  it("bounds generated preferences and refuses theme overrides and unavailable controls", () => {
    const page = (
      raw: string,
      capabilities: { pagination?: boolean; controls?: boolean } = {
        pagination: true,
        controls: true,
      },
    ) => revise("regenerate", raw, shown, people, [], true, capabilities);
    for (const note of [
      "show 0 per page",
      "show 25 per page",
      "show -2 per page",
      "show 1.5 per page",
      "use a grid and show dividers",
      "show red dividers",
      "use a serif font",
    ])
      expect(page(note).problem).toBeTruthy();
    expect(page("show two items at a time").replacement?.layout?.pageSize).toBe(
      2,
    );
    expect(
      page("save and cancel above the choices").replacement?.layout
        ?.actionPlacement,
    ).toBe("above");
    expect(page("page size 2", { controls: true }).problem).toContain("paged");
    expect(page("actions above", {}).problem).toContain("controls");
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

it("queues feedback, preserves canceled and invalid edits, and saves one atomic revision on submit", async () => {
  vi.stubGlobal("crypto", webcrypto);
  const request = vi.fn(async (_path: string, method: string) =>
    method === "GET" ? { scene: shown, rejected: [] } : null,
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
    expect(rendered.feedbackActions?.[2]?.disabled).toBe(false),
  );
  const post = () => request.mock.calls.filter((call) => call[1] === "POST");
  act(() => rendered.feedbackActions![2]!.invoke());
  expect(rendered.command?.label).toBe("Regenerate");
  expect(post()).toHaveLength(0);
  act(() => rendered.command!.cancel());
  expect(post()).toHaveLength(0);
  act(() => rendered.feedbackActions![2]!.invoke());
  await act(async () => rendered.command!.submit("group by missing"));
  expect(rendered.deck?.progress?.message).toContain("no groupable");
  expect(rendered.command).toBeUndefined();
  expect(rendered.deck?.notice).toBeUndefined();
  act(() =>
    rendered.deck!.controls.find((a) => a.label === "Revise request")!.invoke(),
  );
  expect(post()).toHaveLength(0);
  await act(async () =>
    rendered.command!.submit("group by team, compact rows and show dividers"),
  );
  expect(post()).toHaveLength(1);
  expect(post()[0]).toEqual([
    expect.stringMatching(/\/feedback$/),
    "POST",
    {
      action: "regenerate",
      scene: shown,
      replacement: expect.objectContaining({
        layout: expect.objectContaining({
          groupBy: "team",
          rowDensity: "compact",
          rowDividers: "line",
        }),
      }),
    },
    expect.any(AbortSignal),
  ]);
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
  expect(position).toEqual({ resultOffset: 17 });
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
