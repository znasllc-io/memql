import { describe, expect, it, vi } from "vitest";
import { layoutChoiceDeck, type ChoiceDeck } from "../src/choiceDeck";

const c = {
  save() {},
  restore() {},
  measureText: (s: string) => ({ width: Array.from(s).length * 7 }),
} as unknown as CanvasRenderingContext2D;

function wrap(_: CanvasRenderingContext2D, value: string, width: number) {
  const n = Math.max(1, Math.floor(width / 7));
  return Array.from({ length: Math.ceil(value.length / n) }, (__, i) =>
    value.slice(i * n, (i + 1) * n),
  );
}

function directory(count: number): ChoiceDeck {
  return {
    noun: "apps",
    start: 0,
    controls: [
      { label: "Cancel", emphasis: "secondary", invoke: vi.fn() },
      { label: "Save", emphasis: "primary", invoke: vi.fn() },
    ],
    selectStart: vi.fn(),
    choices: {
      layout: "grid",
      items: Array.from({ length: count }, (_, i) => ({
        id: String(i),
        title:
          i % 9 === 7
            ? "Performance and observability settings"
            : "App " + (i + 1),
        detail: i % 3 ? "12 operations" : "",
        selected: false,
      })),
    },
  };
}

const desktop = { x: 90, y: 244, w: 1260, h: 565 };
const phone = { x: 19, y: 206, w: 352, h: 547 };
const compact = { x: 19, y: 178, w: 282, h: 299 };
const short = { x: 19, y: 159, w: 629, h: 148 };

describe("fitted directory", () => {
  it.each([desktop, phone, compact, short])(
    "keeps the dot with the commit pair, clear of every button and the feedback icons",
    (box) => {
      const deck = directory(40);
      for (const filtered of [false, true]) {
        const controls = filtered
          ? [{ label: "Clear filter", invoke: vi.fn() }, ...deck.controls]
          : deck.controls;
        const frame = layoutChoiceDeck(c, { ...deck, filtered, controls }, box, wrap, 3);
        const buttons = frame.controls.buttons;
        expect(buttons.map((b) => b.action.label)).toEqual([
          "Previous", expect.stringMatching(/^Next/),
          ...(filtered ? ["Clear filter"] : []), "Cancel", "Save",
        ]);
        const cancel = buttons.at(-2)!, save = buttons.at(-1)!;
        expect(save.y).toBe(cancel.y);
        const dot = frame.controls.divider!;
        expect(dot.y).toBe(cancel.y + cancel.h / 2);
        expect(dot.x - 2).toBeGreaterThanOrEqual(0);
        expect(dot.x + 2).toBeLessThan(cancel.x);
        for (const button of buttons) {
          expect(button.x + button.w).toBeLessThanOrEqual(box.w);
          expect(button.h).toBeGreaterThanOrEqual(44);
          if (button.y === cancel.y && button !== cancel && button !== save)
            expect(button.x + button.w).toBeLessThan(dot.x - 2);
          expect(frame.feedbackY + 44).toBeLessThanOrEqual(frame.controlsY + button.y);
        }
        if (filtered && box === compact) {
          expect(cancel.y).toBeGreaterThan(buttons[2]!.y);
          expect(frame.middle.h).toBeGreaterThan(44);
          expect(frame.feedbackY + 88).toBeLessThanOrEqual(frame.middle.y);
        }
      }
    },
  );
  it.each([desktop, phone, compact, short])(
    "fits every item into the current window with stationary controls",
    (box) => {
      const deck = directory(55);
      const first = layoutChoiceDeck(c, deck, box, wrap, 3);
      const ids: string[] = [];
      for (const start of first.starts) {
        const frame = layoutChoiceDeck(c, { ...deck, start }, box, wrap, 3);
        expect(frame.controlsY).toBe(first.controlsY);
        expect(frame.feedbackY).toBe(first.feedbackY);
        expect(frame.markerY).toBe(first.markerY);
        const centered = frame.markerY - frame.layout.height / 2;
        expect(frame.contentY).toBe(Math.max(frame.middle.y, Math.min(centered, frame.middle.y + frame.middle.h - frame.layout.height)));
        expect(frame.contentY).toBeGreaterThanOrEqual(frame.middle.y);
        expect(frame.contentY + frame.layout.height).toBeLessThanOrEqual(
          frame.controlsY,
        );
        expect(frame.layout.cards.length).toBeLessThanOrEqual(24);
        expect(frame.layout.cards.length).toBeGreaterThan(0);
        for (const card of frame.layout.cards) {
          expect(card.h).toBeGreaterThanOrEqual(44);
          expect(card.x + card.w).toBeLessThanOrEqual(frame.middle.w + 0.01);
          ids.push(card.item.id);
        }
        expect(frame.controls.buttons.map((b) => [b.x, b.y, b.w, b.h])).toEqual(
          first.controls.buttons.map((b) => [b.x, b.y, b.w, b.h]),
        );
      }
      expect(ids).toEqual(deck.choices.items.map((item) => item.id));
    },
  );

  it.each([desktop, phone, compact, short])(
    "anchors the collection heading independently of page size and match count",
    (box) => {
      const source = directory(22);
      const complete = layoutChoiceDeck(c, source, box, wrap, 3);
      const cases = [
        { ...source, limit: 3, start: 21 },
        { ...directory(1), filtered: true },
        { ...directory(0), filtered: true },
        { ...directory(0) },
        {
          ...source,
          notice: "A long notice about the currently displayed choices.",
        },
      ];
      for (const deck of cases) {
        const current = layoutChoiceDeck(c, deck, box, wrap, 3);
        expect(current.headerY).toBe(complete.headerY);
        expect(current.headerY).toBeLessThan(current.middle.y);
        expect(current.layout.captions).toEqual([]);
        if (current.controls.buttons.length === complete.controls.buttons.length)
          expect(current.controlsY).toBe(complete.controlsY);
        else expect(current.feedbackY).toBe(complete.feedbackY);
        expect(current.heading.label).toBe(
          deck.filtered ? "Search results" : "Apps",
        );
        if (current.notice)
          expect(current.notice.y).toBeLessThan(current.middle.y);
        if (current.layout.cards.length) {
          expect(current.contentY).toBeGreaterThanOrEqual(current.middle.y);
          expect(current.contentY + current.layout.height).toBeLessThanOrEqual(
            current.controlsY,
          );
        }
      }
    },
  );
  it("uses available desktop space, fits smaller displays, and honors a smaller requested amount", () => {
    const deck = directory(22);
    const wide = layoutChoiceDeck(c, deck, desktop, wrap, 3);
    const narrow = layoutChoiceDeck(c, deck, compact, wrap, 3);
    expect(wide.layout.cards).toHaveLength(22);
    expect(narrow.layout.cards.length).toBeLessThan(22);
    const limited = layoutChoiceDeck(
      c,
      { ...deck, limit: 3, start: 15 },
      desktop,
      wrap,
      3,
    );
    expect(limited.pageTitle).toBe("Apps, 16–18 of 22");
    limited.controls.buttons[0]!.action.invoke();
    expect(deck.selectStart).toHaveBeenCalledWith(12);
  });

  it("keeps the first unseen item as the start after changing the requested quantity", () => {
    const deck = { ...directory(40), start: 17, origin: 17, limit: 5 };
    const current = layoutChoiceDeck(c, deck, desktop, wrap, 3);
    expect(current.pageTitle).toBe("Apps, 18–22 of 40");
    expect(current.starts).toContain(17);
    const previous = layoutChoiceDeck(
      c,
      { ...deck, start: 16 },
      desktop,
      wrap,
      3,
    );
    expect(previous.pageTitle).toBe("Apps, 13–17 of 40");
    current.controls.buttons[1]!.action.invoke();
    expect(deck.selectStart).toHaveBeenCalledWith(22);
    expect(
      layoutChoiceDeck(c, { ...deck, start: 22 }, desktop, wrap, 3).layout
        .cards[0]!.item.id,
    ).toBe("22");
  });
});

it("keeps ordered diagrams, properties, and complete scalar text reachable in a fixed viewport", () => {
  const source =
    "  🐝".repeat(83) + "\r\n\r\n    next     line\n" + "machine-".repeat(22);
  const open = vi.fn();
  const deck: ChoiceDeck = {
    ...directory(0),
    controls: [],
    sections: [
      {
        noun: "Relationships",
        diagram: {
          origin: "Fleet",
          branches: Array.from({ length: 9 }, (_, i) => ({
            label: "Team " + i,
            sample: "Node",
            count: i + 1,
            open,
          })),
        },
      },
      {
        noun: "Fields",
        choices: {
          layout: "stack",
          items: [{ id: "machine", title: "Machine", action: open }],
        },
      },
      { noun: "Value", text: source },
    ],
  };
  const box = { x: 16, y: 70, w: 292, h: 205 };
  const first = layoutChoiceDeck(c, deck, box, wrap, 3);
  const branches: string[] = [],
    titles: string[] = [],
    lines: string[] = [];
  for (const start of first.starts) {
    const frame = layoutChoiceDeck(c, { ...deck, start }, box, wrap, 3);
    expect(frame.headerY).toBe(first.headerY);
    expect(frame.contentY).toBeGreaterThanOrEqual(frame.middle.y);
    if (frame.graph) {
      expect(frame.graph.compact).toBe(true);
      for (const branch of frame.graph.diagram.branches) {
        branch.open();
        branches.push(branch.label);
      }
    }
    for (const card of frame.layout.cards) titles.push(card.item.title);
    if (frame.paragraph) lines.push(...frame.paragraph);
  }
  expect(first.starts).toEqual(
    [...new Set(first.starts)].sort((a, b) => a - b),
  );
  expect(branches).toEqual(Array.from({ length: 9 }, (_, i) => "Team " + i));
  expect(open).toHaveBeenCalledTimes(9);
  expect(titles).toEqual(["Machine"]);
  expect(lines.join("")).toBe(source.replace(/[\r\n]/g, ""));
  expect(lines).toContain("");
  expect(first.pageLabels![0]).toContain("Relationships");
  expect(first.pageLabels!.at(-1)).toContain("Value");
});

it("keeps the group and complete 44px option together when only 51px remains", () => {
  const deck = { ...directory(1), controls: [] };
  deck.choices.items[0]!.group = "Appearance";
  const tall = layoutChoiceDeck(
    c,
    deck,
    { x: 0, y: 0, w: 500, h: 200 },
    wrap,
    0,
  );
  const probe = layoutChoiceDeck(
    c,
    deck,
    { x: 0, y: 0, w: 500, h: 110 },
    wrap,
    0,
  );
  const tight = layoutChoiceDeck(
    c,
    deck,
    { x: 0, y: 0, w: 500, h: 110 + 51 - probe.middle.h },
    wrap,
    0,
  );
  expect(tight.middle.h).toBe(51);
  expect(tall.layout.captions).toHaveLength(1);
  expect(tight.layout.inlineGroups).toBe(true);
  const card = tight.layout.cards[0]!;
  expect(card.item.group).toBe("Appearance");
  expect(card.h).toBeGreaterThanOrEqual(44);
  expect(tight.contentY + card.y).toBeGreaterThanOrEqual(tight.middle.y);
  expect(tight.contentY + card.y + card.h).toBeLessThanOrEqual(
    tight.middle.y + tight.middle.h,
  );
});

describe("optional generated pager", () => {
  it.each([false, true])(
    "omits both directions and the paging divider when a filtered=%s collection fits",
    (filtered) => {
      for (const count of [0, 1, 2]) {
        const deck = directory(count);
        const source = { ...deck, filtered };
        const single = layoutChoiceDeck(c, source, desktop, wrap, 3);
        expect(single.starts).toEqual([0]);
        expect(single.controls.buttons.map((b) => b.action.label)).toEqual([
          "Cancel",
          "Save",
        ]);
        expect(single.controls.divider).toBeUndefined();
        const clear = { label: "Clear filter", invoke: vi.fn() };
        const withFilter = layoutChoiceDeck(
          c,
          { ...source, controls: [clear, ...deck.controls] },
          desktop,
          wrap,
          3,
        );
        expect(withFilter.controls.buttons.map((b) => b.action.label)).toEqual([
          "Clear filter",
          "Cancel",
          "Save",
        ]);
        expect(withFilter.controls.divider).toBeDefined();
      }
    },
  );
  it("first fits a small directory in the space saved by omitting the arrows", () => {
    const box = { x: 0, y: 0, w: 338, h: 259 }; // 282px for controls beside the gutter
    const deck = directory(3);
    const choices = {
      layout: "stack" as const,
      items: Array.from({ length: 3 }, (_, i) => ({
        id: String(i),
        title: "Option " + i,
        selected: false,
      })),
    };
    const source = { ...deck, choices, controls: [{ label: "Clear filter", invoke: vi.fn() }, ...deck.controls] };
    const single = layoutChoiceDeck(c, source, box, wrap, 3);
    expect(single.starts).toEqual([0]);
    expect(single.layout.cards.map((card) => card.item.id)).toEqual([
      "0",
      "1",
      "2",
    ]);
    expect(single.controls.buttons.some((b) => b.action.glyph)).toBe(false);
    const multiple = layoutChoiceDeck(
      c,
      {
        ...source,
        sections: [
          { noun: "Items", choices },
          { noun: "Another", text: "value" },
        ],
      },
      box,
      wrap,
      3,
    );
    expect(multiple.starts).toEqual([0, 2, 3]);
    expect(
      multiple.controls.buttons
        .slice(0, 2)
        .map((b) => [b.action.glyph, b.w, b.action.disabled]),
    ).toEqual([
      ["previous", 44, true],
      ["next", 44, false],
    ]);
    const scalar = layoutChoiceDeck(
      c,
      { ...source, sections: [{ noun: "Value", text: "one" }] },
      box,
      wrap,
      3,
    );
    expect(scalar.starts).toEqual([0]);
    expect(scalar.controls.buttons.map((b) => b.action.label)).toEqual([
      "Clear filter",
      "Cancel",
      "Save",
    ]);
  });
});

it("keeps a fitting segmented setting together at page boundaries", () => {
  const options = ["device", "sun", "moon"].map((id, i) => ({
    id, title: i ? id : "A long device preference label ".repeat(20),
    detail: "One short description.", group: "Appearance", exclusiveGroup: "Appearance",
    selected: i === 0, icon: "device" as const,
  }));
  const action = { id: "action", title: "A separate action", detail: "Open configuration.", group: "Other" };
  const deck: ChoiceDeck = {
    ...directory(0), choices: { layout: "segmented", items: [action, ...options, { ...action, id: "after" }] },
  };
  const box = { ...desktop, w: 425, h: 300 };
  const page = layoutChoiceDeck(c, deck, box, wrap, 0);
  expect(page.starts).toEqual([0, 4]);
  expect(page.layout.cards.filter((card) => card.segment)).toHaveLength(3);
  const previous = layoutChoiceDeck(c, { ...deck, origin: 5, start: 4 }, box, wrap, 0);
  expect(previous.starts).toEqual([0, 1]);
  expect(previous.layout.cards.filter((card) => card.segment)).toHaveLength(3);
  const sectioned = layoutChoiceDeck(c, { ...deck, sections: [
    { noun: "Settings", choices: deck.choices }, { noun: "Notes", text: "Later" },
  ] }, box, wrap, 0);
  expect(sectioned.starts).toEqual([0, 4, 5]);
  const explicit = layoutChoiceDeck(c, { ...deck, limit: 2, start: 2 }, desktop, wrap, 0);
  expect(explicit.layout.cards.some((card) => card.segment)).toBe(false);
});

it.each([desktop, phone, compact, short])("reserves the rail before fitting every group and footer", (box) => {
  const all = directory(60);
  const paged = layoutChoiceDeck(c, all, box, wrap, 4);
  for (const deck of [
    { ...all, start: paged.starts.at(-1)! },
    { ...directory(1), notice: "Filtered to one match." },
    { ...directory(0), controls: [] },
  ]) {
    const frame = layoutChoiceDeck(c, deck, box, wrap, deck.choices.items.length ? 4 : 0);
    expect([frame.markerX, frame.markerY]).toEqual([paged.markerX, paged.markerY]);
    const railLeft = frame.markerX - 22;
    expect(frame.middle.x + frame.middle.w).toBeLessThanOrEqual(railLeft - 12);
    expect(box.x + frame.right).toBeLessThanOrEqual(railLeft - 12);
    for (const card of frame.layout.cards)
      expect(frame.middle.x + card.x + card.w).toBeLessThanOrEqual(railLeft - 12);
  }
});

it("fits complete speaker-labelled turns, preserving every line and source offset across narrow pages", () => {
  const request = "List the  open options.\r\n\n" + "follow-up 🐝 ".repeat(14);
  const reply = "Here is the answer.\n  " + "individual-connection-identifier/".repeat(35);
  const base = { ...directory(0), conversation: { request, reply },
    controls: [{ label: "Generate layout", invoke: vi.fn() }] };
  for (const box of [desktop, compact]) {
    const first = layoutChoiceDeck(c, base, box, wrap, 5);
    const text = new Map<string, string[]>();
    for (const start of first.starts) {
      const frame = layoutChoiceDeck(c, { ...base, start }, box, wrap, 5);
      const page = frame.conversationPage!;
      expect(page.start).toBe(start);
      expect(page.height).toBeLessThanOrEqual(frame.middle.h);
      expect(frame.controls.buttons.at(-1)!.action.label).toBe("Generate layout");
      for (const block of page.blocks) {
        expect(block.lines.length).toBeGreaterThan(0);
        text.set(block.speaker, [...(text.get(block.speaker) ?? []), ...block.lines]);
      }
    }
    expect([...text.keys()]).toEqual(["You", "Meli"]);
    expect(text.get("You")!.join("")).toBe(request.replace(/[\r\n]/g, ""));
    expect(text.get("Meli")!.join("")).toBe(reply.replace(/[\r\n]/g, ""));
  }
  const single = layoutChoiceDeck(c, { ...base, conversation: { request: "Use a list.", reply: "" } }, compact, wrap, 5);
  expect(single.conversationPage!.blocks.map(b => b.speaker)).toEqual(["You"]);
  expect(single.heading.detail).toBe("1 message");
});
