import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
} from "@testing-library/react";
import { useState } from "react";
import { afterEach, expect, it, vi } from "vitest";
import {
  drawActionStrip,
  HiveActionStrip,
  stripLayout,
  type HiveMode,
} from "../src/HiveActionStrip";

afterEach(cleanup);
const actions = ["Earlier", "Today", "Later"].map((label) => ({
  label,
  invoke: vi.fn(),
}));
const tools = ["Schedule work", "Start work", "Apps"].map((label) => ({
  label,
  invoke: vi.fn(),
}));
const geometry = (width: number) =>
  stripLayout(width - 38, 19, 110, actions, tools, (text) => text.length * 7);
function model(width = 320) {
  const layout = geometry(width);
  function Surface() {
    const [offset, scroll] = useState(0),
      [mode, setMode] = useState<HiveMode>("hive");
    return (
      <HiveActionStrip
        layout={layout}
        toolbar={{ mode, setMode, utilities: tools }}
        offset={offset}
        scroll={scroll}
        focus={() => {}}
      />
    );
  }
  render(<Surface />);
  return screen.getByRole("toolbar", { name: "Work actions" });
}
function pointer(target: HTMLElement, type: string, x: number, id = 1) {
  const e = Object.assign(
    new Event(type, { bubbles: true, cancelable: true }),
    {
      clientX: x,
      clientY: 120,
      pointerType: "touch",
      isPrimary: true,
      button: 0,
      pointerId: id,
    },
  );
  act(() => {
    target.dispatchEvent(e);
  });
}

it("fades exactly the overflow edges, leaving a clear divider between actions and tools", () => {
  const gradient = vi.fn(() => ({ addColorStop: vi.fn() }));
  const ctx = new Proxy(
    { createLinearGradient: gradient },
    { get: (target, key) => Reflect.get(target, key) ?? (() => {}) },
  ) as unknown as CanvasRenderingContext2D;
  const ink = {
    fg: "#000",
    muted: "#555",
    line: "#ccc",
    panel: "#fff",
    blue: "#446",
    tint: "#fee",
  };
  const layout = geometry(320);
  expect(layout.divider!).toBeGreaterThan(
    layout.items[2]!.x + layout.items[2]!.width,
  );
  expect(layout.items[3]!.x).toBeGreaterThan(layout.divider!);
  for (const [x, count] of [
    [0, 1],
    [12, 2],
    [layout.limit, 1],
  ] as const) {
    gradient.mockClear();
    drawActionStrip(ctx, layout, x, "hive", "", ink);
    expect(gradient).toHaveBeenCalledTimes(count);
  }
  gradient.mockClear();
  drawActionStrip(ctx, geometry(1280), 0, "calendar", "", ink);
  expect(gradient).not.toHaveBeenCalled();
});

it("draws compact paging arrows while keeping their descriptive action names", () => {
  const action = { label: "Next 10 artifacts", glyph: "next" as const, invoke: vi.fn() };
  const layout = stripLayout(320, 0, 0, [action, actions[1]!], [], (text) => text.length * 7, false);
  const fillText = vi.fn();
  const lineTo = vi.fn();
  const ctx = new Proxy({ fillText, lineTo }, {
    get: (target, key) => Reflect.get(target, key) ?? (() => {}),
  }) as unknown as CanvasRenderingContext2D;
  drawActionStrip(ctx, layout, 0, undefined, "", {
    fg: "#161616", muted: "#666", line: "#aaa", panel: "#fff", blue: "#369", tint: "#eee",
  });
  expect(layout.items[0]).toMatchObject({ width: 44, action });
  expect(lineTo).toHaveBeenCalled();
  expect(fillText.mock.calls.map(([label]) => label)).toEqual(["Today"]);
});

it("pans the single row locally and keeps the view switch fixed while offscreen tools receive keyboard focus", () => {
  const strip = model();
  const first = within(strip).getByRole("button", { name: "Earlier" });
  const last = within(strip).getByRole("button", { name: "Apps" });
  const toggle = screen.getByRole("button", { name: "Calendar view" });
  const box = toggle.getAttribute("style");
  const wheel = new WheelEvent("wheel", {
    deltaY: 100,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    strip.dispatchEvent(wheel);
  });
  expect(wheel.defaultPrevented).toBe(true);
  expect(parseFloat(first.style.left)).toBe(-100);
  fireEvent.keyDown(first, { key: "End" });
  expect(document.activeElement).toBe(last);
  expect(
    parseFloat(last.style.left) + parseFloat(last.style.width),
  ).toBeLessThanOrEqual(parseFloat(strip.style.width));
  fireEvent.keyDown(last, { key: "Home" });
  expect(document.activeElement).toBe(first);
  expect(first.style.left).toBe("0px");
  strip.setPointerCapture = vi.fn();
  pointer(first, "pointerdown", 130);
  pointer(first, "pointermove", 95);
  pointer(strip, "pointermove", 50);
  pointer(strip, "pointerup", 50);
  fireEvent.click(first, { detail: 1 });
  expect(first.style.left).toBe("-80px");
  expect(actions[0]!.invoke).not.toHaveBeenCalled();
  expect(toggle.getAttribute("style")).toBe(box);
  fireEvent.click(toggle);
  expect(toggle.getAttribute("aria-pressed")).toBe("true");
  expect(
    screen
      .getByRole("button", { name: "Hive view" })
      .getAttribute("aria-pressed"),
  ).toBe("false");
});
