import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { webcrypto } from "node:crypto";
import { Result } from "../contour/Result";
import type { CanvasView } from "../contour/Canvas";
let rendered: CanvasView;
vi.mock("../contour/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    rendered = view;
    return null;
  },
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
import { checkedScene, compose, contentOf } from "../contour/scene";
import { groupRows, relationship } from "../contour/relationships";
import { revise, sceneEquals } from "../contour/visualFeedback";
import { diagramGeometry } from "../contour/diagram";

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
  await waitFor(() => expect(rendered.actions?.[2]?.disabled).toBe(false));
  const post = () => request.mock.calls.filter((call) => call[1] === "POST");
  act(() => rendered.actions![2]!.invoke());
  expect(rendered.command?.label).toBe("Regenerate");
  expect(post()).toHaveLength(0);
  act(() => rendered.command!.cancel());
  expect(post()).toHaveLength(0);
  act(() => rendered.actions![2]!.invoke());
  act(() => rendered.command!.submit("group by missing"));
  expect(rendered.message).toContain("no groupable");
  expect(post()).toHaveLength(0);
  await act(async () =>
    rendered.command!.submit("group by team and compact rows"),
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
        }),
      }),
    },
    expect.any(AbortSignal),
  ]);
  expect(rendered.command).toBeUndefined();
  expect(rendered.entries?.[0]?.title).toContain("Team");
});
