import { describe, expect, it, vi } from "vitest";
import type { Action } from "../src/Canvas";
import { drawWorkControls, layoutWorkControls } from "../src/workControls";

const context = () => ({
  fillStyle: "",
  strokeStyle: "",
  save() {},
  restore() {},
  beginPath() {},
  roundRect() {},
  stroke() {},
  measureText: (label: string) => ({ width: label.length * 7 }),
  arc: vi.fn(),
  fill: vi.fn(function (this: { fillStyle: string }) {
    return this.fillStyle;
  }),
  fillText: vi.fn(function (this: { fillStyle: string }, label: string) {
    return [label, this.fillStyle];
  }),
});
const ink = {
  fg: "ink",
  panel: "paper",
  line: "line",
  muted: "muted",
  blue: "blue",
  tint: "tint",
};
const cancel: Action = {
  label: "Cancel",
  emphasis: "secondary",
  invoke: vi.fn(),
};
const save: Action = { label: "Save", emphasis: "primary", invoke: vi.fn() };
const more: Action = { label: "More", invoke: vi.fn() };

describe("generated work controls", () => {
  it.each([false, true])(
    "uses the navigation tint for primary, including disabled=%s",
    (disabled) => {
      const paint = context(),
        c = paint as unknown as CanvasRenderingContext2D;
      const group = layoutWorkControls(
        c,
        { actions: [more, cancel, { ...save, disabled }] },
        340,
      );
      drawWorkControls(c, group, 10, 12, 0, 200, ink);
      expect(paint.arc).toHaveBeenCalledTimes(1);
      expect(group.buttons).toHaveLength(3);
      expect(paint.fill.mock.results.map((r) => r.value)).toEqual([
        ink.muted,
        ink.panel,
        ink.panel,
        ink.tint,
      ]);
      expect(paint.fillText.mock.results.map((r) => r.value)).toEqual([
        ["More", ink.fg],
        ["Cancel", ink.fg],
        ["Save", disabled ? ink.muted : ink.blue],
      ]);
    },
  );
  it("separates actions only where both groups are present", () => {
    const c = context() as unknown as CanvasRenderingContext2D;
    for (const actions of [[], [more], [save], [cancel, save]])
      expect(layoutWorkControls(c, { actions }, 340).divider).toBeUndefined();
    for (const actions of [
      [more, cancel],
      [more, save],
    ])
      expect(layoutWorkControls(c, { actions }, 340).divider).toBeDefined();
    const narrow = layoutWorkControls(
      c,
      { actions: [more, cancel, save] },
      108,
      true,
    );
    expect(narrow.buttons[1]!.y).toBe(narrow.buttons[2]!.y);
    expect(narrow.buttons[1]!.x).toBe(0);
    expect(narrow.divider).toBeUndefined();
  });
});
