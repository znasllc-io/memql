import { useState } from "react";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Canvas, type CanvasView } from "../src/Canvas";
import type { ChoiceDeck } from "../src/choiceDeck";
import type { Frame } from "../src/graphics.js";

const gpu = vi.hoisted(() => ({
  draw: vi.fn<(state: Frame) => void>(),
  isDeckTurning: vi.fn(() => false),
  dispose: vi.fn(),
}));
vi.mock("../src/graphics.js", () => ({ graphics: () => gpu }));

beforeEach(() => {
  vi.stubGlobal("Path2D", class {});
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  const ctx = new Proxy(
    {
      measureText: (s: string) => ({ width: s.length * 7 }),
      createLinearGradient: () => ({ addColorStop() {} }),
    },
    { get: (o, k) => Reflect.get(o, k) ?? (() => {}) },
  );
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(
    (() => ctx) as typeof HTMLCanvasElement.prototype.getContext,
  );
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  gpu.draw.mockClear();
  gpu.isDeckTurning.mockReset();
});

const select = vi.fn();
const save = vi.fn();
const makeDeck = (count: number) => ({
  noun: "Apps",
  choices: {
    layout: "grid" as const,
    items: Array.from({ length: count }, (_, i) => ({
      id: String(i),
      title: "App " + i,
      detail: "Authorized operations",
      action: () => select(i),
      selected: false,
    })),
  },
  limit: 3,
  controls: [
    { label: "Save", invoke: save },
    { label: "Cancel", invoke: vi.fn() },
  ],
});

function Surface({
  source = "one",
  count = 30,
  onPages,
}: {
  source?: string;
  count?: number;
  onPages?: ChoiceDeck["onPages"];
}) {
  const [start, selectStart] = useState(0);
  const view: CanvasView = {
    key: "apps",
    headingLayout: "overview",
    heading: "Apps",
    subtitle: "Choose an app.",
    actions: [{ label: "Search", invoke: vi.fn() }],
    hiveHome: { label: "Hive", invoke: vi.fn() },
    secondaryActions: [{ label: "Settings", invoke: vi.fn() }],
    ask: vi.fn(),
    feedbackActions: ["like", "dislike", "regenerate"].map((glyph) => ({
      glyph,
      label: glyph,
      invoke: vi.fn(),
    })),
    deck: {
      ...makeDeck(count),
      sourceKey: source,
      start,
      selectStart,
      onPages,
    },
  };
  return <Canvas view={view} />;
}
const group = (label: string) => screen.getByRole("group", { name: label });
const card = (name: string) => screen.getByRole("button", { name });
const current = () =>
  within(group("Page navigation")).getByRole("button", { current: "page" });
const frame = () => gpu.draw.mock.lastCall![0].deck!;
const rect = (a: HTMLElement) => ({
  x: parseFloat(a.style.left),
  y: parseFloat(a.style.top),
  w: parseFloat(a.style.width),
  h: parseFloat(a.style.height),
});

it.each([
  [320, 568],
  [667, 375],
  [568, 320],
  [1440, 900],
])(
  "flips only current choices at %i×%i with the footer and carousel fixed",
  (w, h) => {
    vi.stubGlobal("innerWidth", w);
    vi.stubGlobal("innerHeight", h);
    render(<Surface />);
    const shelf = screen.getByRole("toolbar", { name: "Work actions" });
    const actions = group("Work controls");
    const next = within(actions).getByRole("button", { name: /^Next / });
    const before = frame(),
      mark = rect(current()),
      saveSpot = rect(card("Save"));
    const home = shelf.style.cssText,
      pageCount = Number(
        current().getAttribute("aria-label")!.split(" of ")[1],
      );
    expect(mark.y + mark.h / 2).toBeCloseTo(before.box.y + before.box.h / 2);
    expect(before.box.w).toBeGreaterThan(w * 0.65);
    expect(rect(card("App 0")).y + rect(card("App 0")).h).toBeLessThanOrEqual(
      saveSpot.y,
    );
    act(() => next.focus());
    fireEvent.click(next);
    expect(frame().page).toBe(1);
    expect(current().getAttribute("aria-label")).toBe(
      "Current group 2 of " + pageCount,
    );
    expect(screen.queryByRole("button", { name: "App 0" })).toBeNull();
    expect(screen.queryByRole("button", { current: "step" })).toBeNull();
    expect(frame().box).toEqual(before.box);
    expect(frame().revision).toBe(before.revision);
    expect(shelf.style.cssText).toBe(home);
    expect(rect(card("Save"))).toEqual(saveSpot);
    expect(rect(current())).toEqual(mark);
    expect(document.activeElement).toBe(next);
    fireEvent.keyDown(current(), { key: "End" });
    expect(frame().page).toBe(pageCount - 1);
    expect(card("App 29")).toBeTruthy();
    gpu.isDeckTurning.mockReturnValue(true);
    select.mockClear();
    save.mockClear();
    fireEvent.click(card("App 29"), { detail: 1 });
    expect(select).not.toHaveBeenCalled();
    fireEvent.click(card("Save"), { detail: 1 });
    expect(save).toHaveBeenCalledOnce();
    fireEvent.click(card("App 29"), { detail: 0 });
    expect(select).toHaveBeenCalledWith(29);
  },
);

it("keeps a centered one-page marker and remeasures a replacement source with identical boundaries", () => {
  const onPages = vi.fn();
  const view = render(<Surface count={1} onPages={onPages} />);
  const revision = frame().revision;
  const first = current();
  expect(first.getAttribute("aria-label")).toBe("Current group 1 of 1");
  expect(onPages).toHaveBeenLastCalledWith([0], 0);
  onPages.mockClear();
  view.rerender(<Surface count={1} source="new query" onPages={onPages} />);
  expect(frame().revision).not.toBe(revision);
  expect(onPages).toHaveBeenCalledTimes(1);
  expect(rect(current())).toEqual(rect(first));
});

it("clips the body to the space between its header and composer when a software keyboard reduces height", () => {
  vi.stubGlobal("innerWidth", 320);
  vi.stubGlobal("innerHeight", 265);
  render(<Surface />);
  const shelf = rect(screen.getByRole("toolbar", { name: "Work actions" }));
  const composer = rect(screen.getByRole("textbox", { name: "Ask the agent" }));
  for (const hit of document.querySelectorAll<HTMLElement>(
    "[data-work-content]",
  )) {
    const box = rect(hit);
    expect(box.y).toBeGreaterThanOrEqual(shelf.y + shelf.h);
    expect(box.y + box.h).toBeLessThanOrEqual(composer.y);
  }
});
