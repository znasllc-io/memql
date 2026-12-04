import { describe, expect, it, vi } from "vitest";
import type { Action } from "../src/Canvas";
import { drawWorkControls, layoutWorkControls } from "../src/workControls";
import { layoutFeedbackFooter } from "../src/workFeedback";

const context = () => ({
  fillStyle: "",
  strokeStyle: "",
  save() {},
  restore() {},
  beginPath() {},
  roundRect() {},
  moveTo: vi.fn(),
  lineTo: vi.fn(),
  stroke: vi.fn(function (this: { strokeStyle: string }) {
    return this.strokeStyle;
  }),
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
    "uses a neutral surface and label when the primary action is disabled=%s",
    (disabled) => {
      const paint = context(),
        c = paint as unknown as CanvasRenderingContext2D;
      const group = layoutWorkControls(
        c,
        { actions: [more, cancel, { ...save, disabled }] },
        340,
      );
      drawWorkControls(c, group, 10, 12, 0, 200, ink);
      expect(paint.arc).toHaveBeenCalledTimes(2);
      expect(group.buttons).toHaveLength(3);
      expect(paint.fill.mock.results.map((r) => r.value)).toEqual([
        ink.muted,
        ink.muted,
        ink.panel,
        ink.panel,
        disabled ? ink.panel : ink.tint,
      ]);
      expect(paint.fillText.mock.results.map((r) => r.value)).toEqual([
        ["More", ink.fg],
        ["Cancel", ink.fg],
        ["Save", disabled ? ink.muted : ink.blue],
      ]);
    },
  );
  it.each([true, false])(
    "paints only mirrored paging arrows and keeps full labels for assistive technology, compact=%s",
    (compact) => {
      const paint = context(),
        c = paint as unknown as CanvasRenderingContext2D;
      const controls = [
        {
          label: "Previous 2",
          glyph: "previous",
          disabled: true,
          invoke: vi.fn(),
        },
        { label: "Next 24", glyph: "next", invoke: vi.fn() },
        { label: "Open work calendar", invoke: vi.fn() },
        cancel,
        save,
      ];
      const layout = layoutWorkControls(c, { actions: controls }, 670, compact);
      const [previous, next, wide] = layout.buttons;
      expect(layout.buttons.map((b) => b.action.label)).toEqual(
        controls.map((a) => a.label),
      );
      expect(previous!.action.disabled).toBe(true);
      expect(next!.x).toBeGreaterThanOrEqual(previous!.x + 44);
      for (const button of [previous!, next!])
        expect([button.w, button.h]).toEqual([44, 44]);
      expect(wide!.w).toBeGreaterThan(c.measureText(wide!.action.label).width);
      const changed = layoutWorkControls(
        c,
        {
          actions: controls.map((a) =>
            a.glyph
              ? { ...a, label: a.label + " records", disabled: !a.disabled }
              : a,
          ),
        },
        670,
        compact,
      );
      expect(changed.buttons.map(({ x, y, w, h }) => [x, y, w, h])).toEqual(
        layout.buttons.map(({ x, y, w, h }) => [x, y, w, h]),
      );
      drawWorkControls(c, layout, 10, 12, 0, 500, ink);
      expect(paint.fillText.mock.calls.map(([label]) => label)).toEqual([
        "Open work calendar",
        "Cancel",
        "Save",
      ]);
      const center = (b: typeof previous) =>
        [10 + b!.x + b!.w / 2, 12 + b!.y + b!.h / 2] as const;
      const [px, py] = center(previous),
        [nx, ny] = center(next);
      expect(paint.moveTo.mock.calls).toEqual([
        [px + 7, py],
        [px - 2, py - 5],
        [nx - 7, ny],
        [nx + 2, ny - 5],
      ]);
      expect(paint.lineTo.mock.calls).toEqual([
        [px - 7, py],
        [px - 7, py],
        [px - 2, py + 5],
        [nx + 7, ny],
        [nx + 7, ny],
        [nx + 2, ny + 5],
      ]);
      expect(paint.stroke.mock.results.slice(0, 4).map((v) => v.value)).toEqual(
        [ink.line, ink.muted, ink.line, ink.fg],
      );
    },
  );
  it("centers a dot between paired commit actions and separates preceding controls", () => {
    const c = context() as unknown as CanvasRenderingContext2D;
    for (const actions of [[], [more], [save], [cancel]])
      expect(layoutWorkControls(c, { actions }, 340).dividers).toHaveLength(0);
    for (const actions of [
      [more, cancel],
      [more, save],
      [cancel, save],
    ])
      expect(layoutWorkControls(c, { actions }, 340).dividers).toHaveLength(1);
    const narrow = layoutWorkControls(
      c,
      { actions: [more, cancel, save] },
      108,
      true,
    );
    expect(narrow.buttons[1]!.y).toBe(narrow.buttons[2]!.y);
    expect(narrow.buttons[1]!.x).toBe(0);
    const [, a, b] = narrow.buttons;
    expect(narrow.dividers).toEqual([{ x: (a!.x + a!.w + b!.x) / 2, y: a!.y + a!.h / 2 }]);
    const stacked = layoutWorkControls(c, { actions: [cancel, save] }, 90, true);
    expect(stacked.buttons[1]!.y).toBeGreaterThan(stacked.buttons[0]!.y);
    expect(stacked.dividers).toHaveLength(0);
  });
  it.each([140, 239, 720])("keeps the review separator between Keep editing and Save changes at %ipx", width => {
    const c = context() as unknown as CanvasRenderingContext2D;
    const actions: Action[] = [
      { label: "Discard changes", invoke: vi.fn() },
      { label: "Keep editing", emphasis: "secondary", separatorBefore: false, invoke: vi.fn() },
      { label: "Save changes", emphasis: "primary", separatorBefore: true, invoke: vi.fn() },
    ];
    const { buttons, dividers } = layoutFeedbackFooter(c, actions, width, 0);
    const [discard, keep, commit] = buttons;
    expect(buttons.map(b => b.action.label)).toEqual(actions.map(a => a.label));
    expect(dividers).toHaveLength(1);
    const [dot] = dividers;
    if (keep!.y === commit!.y) {
      expect(dot!.x).toBe((keep!.x + keep!.w + commit!.x) / 2);
      expect(dot!.y).toBe(keep!.y + keep!.h / 2);
    } else {
      expect(dot!.y).toBe((keep!.y + keep!.h + commit!.y) / 2);
      expect(dot!.x).toBeGreaterThan(keep!.x);
      expect(dot!.x).toBeLessThan(keep!.x + keep!.w);
    }
    if (discard!.y !== keep!.y) expect(keep!.x).toBe(0);
    if (width >= 239) expect(keep!.y).toBe(commit!.y);
    for (const [i, target] of buttons.entries()) {
      expect(target.w).toBeGreaterThanOrEqual(44);
      expect(target.h).toBeGreaterThanOrEqual(44);
      expect(target.x + target.w).toBeLessThanOrEqual(width);
      for (const next of buttons.slice(i + 1)) {
        expect(next.x >= target.x + target.w || next.y >= target.y + target.h).toBe(true);
      }
    }
  });
});

it("fits a retry label, filled ink dot and live time inside a single 44px action", () => {
  const paint = context(), c = paint as unknown as CanvasRenderingContext2D;
  const retry = { label: "Try again", detailLabel: "10h 42m", disabled: true, invoke: vi.fn() };
  const layout = layoutWorkControls(c, { actions: [retry] }, 212, true);
  const box = layout.buttons[0]!;
  expect(box.h).toBe(44);
  expect(layout.buttons).toHaveLength(1);
  expect(layout.dividers).toHaveLength(0);
  drawWorkControls(c, layout, 0, 0, 0, 200, ink);
  const texts = paint.fillText.mock.calls as unknown as [string, number, number, number][];
  const [label, time] = texts;
  const [x, y, radius] = paint.arc.mock.calls[0]!;
  expect(texts.map((t) => t[0])).toEqual(["Try again", "10h 42m"]);
  expect(paint.arc).toHaveBeenCalledTimes(1);
  expect([y, radius]).toEqual([box.y + box.h / 2, 2]);
  expect(label![1] - label![3] / 2).toBeGreaterThan(box.x);
  expect(label![1] + label![3] / 2).toBeLessThan(x - radius);
  expect(time![1] - time![3] / 2).toBeGreaterThan(x + radius);
  expect(time![1] + time![3] / 2).toBeLessThan(box.x + box.w);
});

describe("layout options in the work footer", () => {
  it("reserves one row when the phone keyboard leaves little reading height", () => {
    const c = context() as unknown as CanvasRenderingContext2D;
    const layout = layoutFeedbackFooter(c, [cancel, save], 226, 6, true, true);
    expect(layout.scrollable).toBe(true);
    expect(layout.height).toBe(53);
    expect(layout.pill!.w).toBeGreaterThanOrEqual(88);
    expect(layout.options.map(({ x, y, w, h }) => [x, y, w, h]))
      .toEqual(Array.from({ length: 6 }, (_, i) => [44 * i, 3, 44, 44]));
    expect(layout.buttons[0]!.x).toBeGreaterThan(layout.pill!.w);
    expect(layout.buttons[1]!.x + layout.buttons[1]!.w).toBeLessThanOrEqual(226);
    expect(layout.dividers).toHaveLength(1);
  });
  it.each([226, 286, 800])("fits all six touch targets and the commit pair in %spx", width => {
    const c = context() as unknown as CanvasRenderingContext2D;
    const closed = layoutFeedbackFooter(c, [cancel, save], width, 1);
    const open = layoutFeedbackFooter(c, [cancel, save], width, 6);
    expect(closed.options).toHaveLength(1);
    expect(open.options).toHaveLength(6);
    expect(open.options[0]).toEqual(closed.options[0]);
    expect(open.buttons.map(b => b.action.label)).toEqual(["Cancel", "Save"]);
    expect(open.dividers).toHaveLength(1);
    expect(open.pill!.w).toBeGreaterThan(closed.pill!.w);
    const targets = [...open.options, ...open.buttons];
    for (const [i, target] of targets.entries()) {
      expect(target.w).toBeGreaterThanOrEqual(44);
      expect(target.h).toBeGreaterThanOrEqual(44);
      expect(target.x + target.w).toBeLessThanOrEqual(width);
      expect(target.y + target.h).toBeLessThanOrEqual(open.height);
      for (const other of targets.slice(i + 1)) {
        expect(other.x >= target.x + target.w || target.x >= other.x + other.w ||
          other.y >= target.y + target.h || target.y >= other.y + other.h).toBe(true);
      }
    }
    if (width === 800) {
      expect(open.buttons[0]!.x - closed.buttons[0]!.x).toBe(5 * 44);
      expect(open.height).toBe(closed.height);
    } else {
      expect(open.height).toBeLessThanOrEqual(105);
    }
  });
});
