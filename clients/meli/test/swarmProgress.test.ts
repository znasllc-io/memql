import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { progressTile } from "../src/swarmProgress";
import { revealsRevision, turnDirection } from "../src/deckMotion.js";
import type { DeckFrame } from "../src/graphics.js";

const translate = vi.fn(), fillText = vi.fn();
const pen = new Proxy({
  measureText: (s: string) => ({ width: s.length * 7 }), translate, fillText,
}, { get: (o, k) => Reflect.get(o, k) ?? (() => {}) });
beforeEach(() => {
  vi.clearAllMocks();
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(
    (() => pen) as unknown as typeof HTMLCanvasElement.prototype.getContext,
  );
});
afterEach(() => vi.restoreAllMocks());
const working = { id: "r1", message: "Choosing a layout", state: "loading" as const };
const middle = { x: 12, y: 220, w: 370, h: 292 };

it("fits the swarm inside the middle, keeps reduced motion still, and animates ordinary flight", () => {
  const tile = progressTile();
  const draw = (t: number, reduced: boolean) => {
    translate.mockClear();
    expect(tile.paint(working, middle, 2, 2, true, t, reduced)).toEqual({ x: 24, y: 514 });
    return translate.mock.calls.map(([x, y]) => [x, y]);
  };
  const bees = draw(0, true);
  expect(bees.length).toBeGreaterThan(24);
  expect(bees.every(([x, y]) => x > 8 && x < 362 && y > 8 && y < 200)).toBe(true);
  expect(draw(450, true)).toEqual(bees);
  expect(draw(450, false)).not.toEqual(bees);
  expect(tile.image.width).toBe(740);
  expect(tile.image.height).toBe(436);
});

it("crossfades actual step text and replaces a failure with a readable static caption", () => {
  const tile = progressTile();
  tile.paint(working, middle, 1, 1, false, 0, false);
  const saving = { ...working, message: "Saving your layout" };
  fillText.mockClear();
  tile.paint(saving, middle, 1, 1, false, 50, false);
  expect(fillText.mock.calls.map(([s]) => s)).toEqual([working.message]);
  fillText.mockClear();
  tile.paint(saving, middle, 1, 1, false, 350, false);
  expect(fillText.mock.calls.map(([s]) => s)).toEqual([saving.message]);
  translate.mockClear();
  fillText.mockClear();
  tile.paint({ ...working, state: "error", message: "Couldn’t save this layout." }, middle, 1, 1, true, 360, false);
  expect(translate).not.toHaveBeenCalled();
  expect(fillText.mock.calls[0]?.[0]).toBe("Couldn’t save this layout.");
});

it("turns across different fitted layouts only for an explicit visual revision in the same authorized trail", () => {
  const deck = (group: string, fit: string): DeckFrame => ({
    revision: 1, page: 0, box: middle, trail: { group, fit, authority: "owner", workspace: "settings" },
  });
  const original = deck("first", "grid"), pending = deck("second", "progress"), final = deck("second", "stack");
  original.suspended = true;
  pending.progress = working;
  pending.trail!.turn = { serial: 1, from: "first", to: "second", direction: "forward" };
  expect(turnDirection(original, pending)).toBe(0);
  pending.trail!.turn.allowLayoutChange = true;
  expect(turnDirection(original, pending)).toBe(1);
  expect(revealsRevision(pending, final)).toBe(true);
  expect(revealsRevision(pending, original)).toBe(false);
  final.trail!.authority = "other";
  expect(revealsRevision(pending, final)).toBe(false);
  pending.trail!.workspace = "apps";
  expect(turnDirection(original, pending)).toBe(0);
});
