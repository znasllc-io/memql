import { expect, it, vi } from "vitest";
import { drawChoices, layoutChoices, type WorkChoice } from "../src/workChoices";
import { hasDistinctChoiceIcons, type ChoiceIcon } from "../src/segmentedChoices";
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

function brush() {
  return {
    save: vi.fn(), restore: vi.fn(), beginPath: vi.fn(), roundRect: vi.fn(), fill: vi.fn(),
    arc: vi.fn(), moveTo: vi.fn(), lineTo: vi.fn(), fillRect: vi.fn(), fillText: vi.fn(),
    translate: vi.fn(), bezierCurveTo: vi.fn(), closePath: vi.fn(),
    lineWidth: 0, strokeStyle: "",
    stroke: vi.fn(function (this: { lineWidth: number; strokeStyle: string }) {
      return [this.lineWidth, this.strokeStyle];
    }),
  };
}

it.each(["stack", "grid"] as const)("draws independent selection markers and dividers in a %s, preserving destination chevrons", layout => {
  for (const selectionIndicator of ["circle", "check", "highlight"] as const) {
    for (const dividers of ["none", "line"] as const) {
      const frame = layoutChoices(c, {title: "", choices: {layout, items, selectionIndicator, dividers}},
        246, words, {columns: 1});
      for (const night of [false, true]) {
        const paint = brush();
        const ink = {fg: night ? "#eee" : "#242323", muted: night ? "#bbb" : "#65605b",
          line: night ? "#4a443f" : "#cec7bc", panel: night ? "#201e20" : "#f7f4ec",
          accent: night ? "#b4b9e0" : "#535782", tint: night ? "#292934" : "#edeef5"};
        drawChoices(paint as unknown as CanvasRenderingContext2D, frame, 0, 0, 0, frame.height, ink);
        expect(paint.arc).toHaveBeenCalledTimes(selectionIndicator === "circle" ? 2 : 0);
        // Two strokes form the destination chevron; only the selected option gets a tick.
        expect(paint.lineTo).toHaveBeenCalledTimes(selectionIndicator === "highlight" ? 2 : 4);
        expect(paint.fillRect).toHaveBeenCalledTimes(layout === "stack" && dividers === "line" ? 1 : 0);
        if (selectionIndicator === "highlight")
          expect(paint.stroke.mock.results.map(s => s.value)).toContainEqual([2, ink.accent]);
      }
      const [selected, unselected, destination] = frame.cards;
      expect(destination!.marker).toBe("chevron");
      expect(selected!.textWidth).toBe(unselected!.textWidth);
      expect(selected!.textWidth).toBe(246 - frame.inset * 2 - (selectionIndicator === "highlight" ? 0 : 26));
      expect(frame.cards.every(card => card.h >= 44)).toBe(true);
    }
  }
});

it.each(["stack", "grid"] as const)("measures and draws only provided icons in a %s when requested", layout => {
  const options = items.map((item, index) => index === 0 ? {...item, icon: "moon" as const} : item);
  for (const choiceIcons of ["auto", "show", "hide"] as const) {
    const frame = layoutChoices(c, {title: "", choices: {layout, items:options, choiceIcons, selectionIndicator:"highlight"}},
      245, words, {columns:1});
    const [first, second] = frame.cards;
    expect(first!.leadingIcon).toBe(choiceIcons === "show" ? "moon" : undefined);
    expect(second!.leadingIcon).toBeUndefined();
    const reserved = choiceIcons === "show" ? 26 : 0;
    expect(second!.textWidth - first!.textWidth).toBe(reserved);
    const paint = brush();
    drawChoices(paint as unknown as CanvasRenderingContext2D, frame, 0, 0, 0, frame.height,
      {fg:"ink", muted:"soft", line:"line", panel:"paper", accent:"blue", tint:"tint"});
    expect(paint.translate).toHaveBeenCalledTimes(choiceIcons === "show" ? 1 : 0);
    const firstLabel = paint.fillText.mock.calls.find(([line]) => line === first!.title[0]);
    expect(firstLabel?.[1]).toBe(frame.inset + reserved);
    expect(firstLabel?.[3]).toBe(first!.textWidth);
  }
});

it("retains segmented labels in explicit icon and text-only presentations on a narrow phone", () => {
  const options = ["Follow device", "Light", "Dark"].map((title, i) => ({
    id:String(i), title, icon:(["device", "sun", "moon"] as const)[i], exclusiveGroup:"Appearance",
    selected:i === 0, detail:"Current option description",
  }));
  for (const choiceIcons of ["auto", "show", "hide"] as const) {
    const frame = layoutChoices(c, {title:"", choices:{layout:"segmented", items:options, choiceIcons}},
      168, words, {columns:1, concise:true});
    expect(frame.cards.every(card => card.segment?.showIcon === (choiceIcons !== "hide"))).toBe(true);
    expect(frame.cards.map(card => card.title.join(" "))).toEqual(
      choiceIcons === "auto" ? ["", "", ""] : options.map(item => item.title));
    expect(frame.cards.every(card => card.w >= 44 && card.h >= 44)).toBe(true);
    const captions = frame.captions.filter(caption => caption.subtitle);
    expect(captions).toHaveLength(1);
    expect(captions[0]!.lines.join(" ")).toBe(choiceIcons === "auto"
      ? "Follow device · Current option description" : "Current option description");
  }
});

const appearance = ([
  { id: "device", title: "Follow device", icon: "device", detail: "Match your device’s appearance." },
  { id: "light", title: "Light", icon: "sun" },
  { id: "dark", title: "Dark", icon: "moon", detail: "Light ink on a dark canvas." },
] satisfies WorkChoice[]).map(item => ({...item, exclusiveGroup: "Appearance", group: "Appearance"}));

it.each([132, 960])("identifies the icon-only selection below stable touch targets at %ipx", width => {
  const measure = (selection: number) => layoutChoices(c, {
    title: "", choices: {layout: "segmented", choiceIcons: "only", items: [
      ...appearance.map((item, i) => ({...item, selected: i === selection})), items[2]!,
    ]},
  }, width, words, {columns: 1});

  const device = measure(0), light = measure(1);
  const selectedCaption = (layout: typeof device) => layout.captions.find(caption => caption.subtitle)!;
  expect(hasDistinctChoiceIcons(appearance)).toBe(true);
  expect(selectedCaption(device).lines.join(" ")).toBe("Follow device · Match your device’s appearance.");
  expect(selectedCaption(light).lines).toEqual(["Light"]);
  if (width < 200) expect(selectedCaption(device).lines.length).toBeGreaterThan(1);
  else expect(selectedCaption(device).lines).toHaveLength(1);
  expect(device.cards.at(-1)!.y).toBe(light.cards.at(-1)!.y);
  expect(device.cards.at(-1)!.marker).toBe("chevron");
  const segments = device.cards.slice(0, 3);
  expect(segments.every(card => card.segment?.showIcon && !card.title.length)).toBe(true);
  expect(segments.every(card => card.w >= 44 && card.w <= 56 && card.h >= 44)).toBe(true);
  expect(selectedCaption(device).y).toBeGreaterThan(segments[0]!.y + segments[0]!.h);
  const paint = brush();
  drawChoices(paint as unknown as CanvasRenderingContext2D, device, 0, 0, 0, device.height,
    {fg: "ink", muted: "soft", line: "line", panel: "paper", accent: "blue", tint: "tint"});
  expect(paint.translate).toHaveBeenCalledTimes(3);
  expect(paint.fillText.mock.calls.map(([line]) => line)).toContain(selectedCaption(device).lines[0]);
  expect(paint.fillText.mock.calls.map(([line]) => line)).not.toContain("Dark");
});

it.each([undefined, "sun", "unrecognized"])("falls back to readable segmented labels when the third icon is %s", icon => {
  const options = appearance.map((item, i) => ({
    ...item, selected: i === 0, icon: i === 2 ? icon as ChoiceIcon | undefined : item.icon,
  }));
  expect(hasDistinctChoiceIcons(options)).toBe(false);
  for (const choiceIcons of ["only", "auto"] as const) {
    const frame = layoutChoices(c, {title: "", choices: {layout: "segmented", choiceIcons, items: options}},
      168, words, {columns: 1, concise: true});
    expect(frame.cards.every(card => card.segment?.showIcon === (choiceIcons === "auto" && icon === "sun"))).toBe(true);
    expect(frame.cards.map(card => card.title.join(" "))).toEqual(options.map(item => item.title));
    expect(frame.captions.find(caption => caption.subtitle)?.lines.join(" ")).toBe(options[0]!.detail);
  }
});

it("measures the selected option's help once below the entire segmented group", () => {
  const options = items.map((item, index) => item.selected === undefined ? item : {
    ...item, exclusiveGroup: "Appearance", icon: (["device", "sun"] as const)[index],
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
    const current = frame.cards.find(card => card.item.selected)!.item;
    expect(help[0]!.lines.join(" ")).toBe(current.title + " · " + current.detail);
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
