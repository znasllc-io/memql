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
const short = { x: 19, y: 178, w: 629, h: 129 };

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
          const feedbackTop = frame.feedbackY + 2;
          if (frame.controlsY + button.y + button.h > feedbackTop &&
              frame.controlsY + button.y < feedbackTop + 44)
            expect(button.x + button.w + 12).toBeLessThanOrEqual(box.w - 3 * 44);
        }
        if (filtered && box === compact) {
          expect(cancel.y).toBeGreaterThan(buttons[2]!.y);
          expect(frame.middle.h).toBeGreaterThan(44);
          expect(frame.feedbackY + 2).toBeLessThan(frame.controlsY + save.y + save.h);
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
        expect(frame.markerY).toBe(frame.contentY + frame.layout.height / 2);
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
        expect(current.controlsY).toBe(complete.controlsY);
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
