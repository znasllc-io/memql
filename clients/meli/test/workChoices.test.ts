import { expect, it, vi } from "vitest";
import { layoutChoices, type WorkChoice } from "../src/workChoices";
import type { Entry } from "../src/Canvas";

const words = (ctx: CanvasRenderingContext2D, s: string, width: number) => {
  const lines: string[] = [];
  let line = "";
  for (const word of s.split(" ")) {
    if (line && ctx.measureText(line + " " + word).width > width) {
      lines.push(line);
      line = "";
    }
    line += (line ? " " : "") + word;
  }
  return [...lines, line];
};
const c = {
  save: vi.fn(),
  restore: vi.fn(),
  measureText: (s: string) => ({ width: s.length * 7 }),
} as unknown as CanvasRenderingContext2D;
const items: WorkChoice[] = [
  {
    id: "1",
    title: "Follow the appearance from my current device",
    detail:
      "Use the appearance selected on this device and follow changes automatically.",
    selected: true,
    group: "Appearance",
  },
  {
    id: "2",
    title: "Light appearance",
    detail: "Use warm paper and carbon ink.",
    selected: false,
    group: "Appearance",
  },
  {
    id: "3",
    title: "Workspace settings",
    detail: "Open authorized workspace settings.",
    group: "Workspace",
    action: vi.fn(),
  },
];
const entry: Entry = { title: "Options", choices: { items, layout: "grid" } };

it("uses separate cells with sufficient height for each line and a new row for a new group", () => {
  const mobile = layoutChoices(c, entry, 278, words),
    desktop = layoutChoices(c, entry, 944, words);
  expect(mobile.cards[0]!.title.length).toBeGreaterThan(1);
  expect(mobile.cards[1]!.x).toBe(mobile.cards[0]!.x);
  expect(mobile.cards[1]!.y).toBeGreaterThan(
    mobile.cards[0]!.y + mobile.cards[0]!.h,
  );
  expect(desktop.cards[1]!.y).toBe(desktop.cards[0]!.y);
  expect(desktop.cards[2]!.y).toBeGreaterThan(
    desktop.cards[1]!.y + desktop.cards[1]!.h,
  );
  for (const card of mobile.cards)
    expect(card.h).toBeGreaterThan(
      card.title.length * 21 + card.detail.length * 18,
    );
  expect(desktop.captions.flatMap((c) => c.lines)).toEqual([
    "Options",
    "Appearance",
    "Workspace",
  ]);
});

it("fits compact and wide regenerated variants without changing the source, even with a single grid item", () => {
  const regular = layoutChoices(c, entry, 278, words);
  const wide = layoutChoices(
    c,
    { ...entry, choices: { ...entry.choices!, spacing: "wide" } },
    278,
    words,
  );
  const compact = layoutChoices(
    c,
    { ...entry, choices: { ...entry.choices!, density: "compact" } },
    278,
    words,
  );
  expect(wide.height).toBeGreaterThan(regular.height);
  expect(compact.height).toBeLessThan(regular.height);
  const single = layoutChoices(
    c,
    { title: "", choices: { layout: "grid", items: [items[0]!] } },
    1000,
    words,
  );
  expect(single.cards[0]!.w).toBeLessThan(400);
  expect(single.captions.flatMap((c) => c.lines)).toEqual(["Appearance"]);
});

it("paints one optional hairline between adjacent records in the same list group", () => {
  for (const layout of ["stack", "grid"] as const) {
    for (const dividers of ["none", "line"] as const) {
      const result = layoutChoices(
        c,
        { title: "", choices: { layout, dividers, items } },
        320,
        words,
      );
      if (layout === "grid" || dividers === "none") {
        expect(result.separators).toEqual([]);
      } else {
        expect(result.separators).toHaveLength(1);
        expect(result.separators[0]!.y).toBeGreaterThan(
          result.cards[0]!.y + result.cards[0]!.h,
        );
        expect(result.separators[0]!.y).toBeLessThan(result.cards[1]!.y);
      }
    }
  }
});

it("measures the selected option's help once below the entire segmented group", () => {
  const options = items.map((item) => item.selected === undefined ? item : {
    ...item, exclusiveGroup: "Appearance", icon: "sun" as const,
  });
  function measure(items: WorkChoice[], width = 275) {
    return layoutChoices(c, { title: "", choices: { layout: "segmented", items } },
      width, words, { columns: 1 });
  }
  const first = measure(options);
  const second = measure(options.map((item) => item.selected === undefined ? item :
    { ...item, selected: !item.selected }));
  for (const frame of [first, second]) {
    const [a, b, workspace] = frame.cards;
    expect(a!.y).toBe(b!.y);
    expect(a!.h).toBeGreaterThanOrEqual(44);
    expect(a!.w).toBeGreaterThanOrEqual(44);
    expect(b!.x).toEqual(a!.x + a!.w);
    expect(a!.title).toEqual([]);
    expect(b!.title).toEqual([]);
    expect(a!.detail).toEqual([]);
    expect(b!.detail).toEqual([]);
    expect(workspace!.segment).toBeUndefined();
    const help = frame.captions.filter((caption) => caption.subtitle);
    expect(help).toHaveLength(1);
    expect(help[0]!.y).toBeGreaterThan(a!.y + a!.h);
    expect(help[0]!.lines.join(" ")).toBe(frame.cards.find((card) => card.item.selected)!.item.detail);
    expect(workspace!.y).toBeGreaterThan(help[0]!.y + help[0]!.lines.length * 19);
  }
  expect(first.cards[2]!.y).toBe(second.cards[2]!.y);
  expect(measure(options, 75).cards.every((card) => !card.segment)).toBe(true);
});

it("measures full wrapped descriptions and distributes spare height at section boundaries", () => {
  const grouped = {
    title: "",
    choices: {
      layout: "stack" as const,
      items: [
        { id: "one", title: "Light", group: "Appearance" },
        { id: "two", title: "Dark", detail: "A longer description that wraps across several lines in the narrower content column.", group: "Appearance" },
        { id: "three", title: "Workspace settings", group: "Workspace" },
      ],
    },
  };
  const natural = layoutChoices(c, grouped, 186, words, { columns: 1 });
  const layout = (height: number) =>
    layoutChoices(c, grouped, 186, words, { columns: 1, availableHeight: height });
  const gap = (result: typeof natural) => {
    const last = result.cards[1]!;
    return result.captions[1]!.y - (last.y + last.h);
  };
  expect(natural.cards[1]!.detail.length).toBeGreaterThan(2);
  const next = layout(natural.height + 100);
  expect(next.cards[1]!.y).toBe(natural.cards[1]!.y);
  expect(gap(layout(natural.height))).toBe(gap(natural));
  expect(gap(next)).toBeGreaterThan(gap(natural) + 28);
  expect(next.height).toBeLessThan(natural.height + 100);
  const first = next.cards[0]!;
  expect(gap(next)).toBeGreaterThan(2 * (next.cards[1]!.y - first.y - first.h));
});
