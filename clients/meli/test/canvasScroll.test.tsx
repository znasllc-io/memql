import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Canvas, type CanvasView } from "../src/Canvas";
import { MeliFailure, problem } from "../src/problems";
import type { CanvasPosition } from "../src/navigation";

const hiveHighlight = vi.hoisted(() => vi.fn());
vi.mock("../src/graphics.js", () => ({
  graphics: () => ({
    draw() {},
    dispose() {},
    highlightHive: hiveHighlight,
    moveHive() {},
  }),
}));

function session(count: number): CanvasView {
  return {
    key: "session",
    heading: "Your work",
    position: {},
    receipt: { anchor: "work" },
    entries: [
      { title: "Work", kind: "section", anchor: "work" },
      ...Array.from({ length: count }, (_, i) => ({
        title: "Record " + (i + 1),
        action: vi.fn(),
      })),
    ],
    ask: vi.fn(),
  };
}

function offset(position: CanvasPosition) {
  const saved = position.receipt!;
  return saved.intro + saved.offset;
}

function wheel(target: Element, deltaY: number, options: WheelEventInit = {}) {
  const event = new WheelEvent("wheel", {
    bubbles: true,
    cancelable: true,
    deltaY,
    ...options,
  });
  target.dispatchEvent(event);
  return event;
}

function pointer(target: Element, type: string, y: number) {
  const event = new Event(type, { bubbles: true });
  Object.assign(event, {
    pointerId: 11,
    pointerType: "touch",
    isPrimary: true,
    clientX: 100,
    clientY: y,
  });
  act(() => target.dispatchEvent(event));
}

describe("Meli canvas scrolling", () => {
  beforeEach(() => {
    vi.stubGlobal("Path2D", class {});
    const noop = () => {};
    const ctx = new Proxy(
      { measureText: (s: string) => ({ width: s.length * 8 }) },
      { get: (target, key) => Reflect.get(target, key) ?? noop },
    );
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(
      (() => ctx) as typeof HTMLCanvasElement.prototype.getContext,
    );
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("focuses the matching WebGL region from a period row and keeps zoom buttons outside the mesh", () => {
    const open = vi.fn();
    render(
      <Canvas
        view={{
          key: "history",
          heading: "Your Hive",
          hive: true,
          entries: [{ key: "2026/12", title: "December", action: open }],
          hiveMap: {
            items: [
              { key: "w1", group: "2026/11", hiveKind: "cell", status: 1 },
              { key: "w2", group: "2026/12", hiveKind: "cell", status: 2 },
              { key: "w3", group: "2026/12", hiveKind: "cell", status: 0 },
            ],
            open,
          },
        }}
      />,
    );
    const mesh = screen.getByRole("group", { name: "3D Hive camera" });
    fireEvent.click(screen.getByRole("button", { name: "Hive camera controls" }));
    for (const name of ["Zoom 3D model in", "Zoom 3D model out"]) {
      const button = screen.getByRole("button", { name });
      const right =
        parseFloat(button.style.left) + parseFloat(button.style.width);
      const bottom =
        parseFloat(button.style.top) + parseFloat(button.style.height);
      expect(
        right <= parseFloat(mesh.style.left) ||
          bottom <= parseFloat(mesh.style.top) ||
          parseFloat(button.style.left) >=
            parseFloat(mesh.style.left) + parseFloat(mesh.style.width),
      ).toBe(true);
    }
    const period = screen.getByRole("button", { name: /December · Open/ });
    fireEvent.focus(period);
    expect(hiveHighlight).toHaveBeenLastCalledWith(2);
    fireEvent.blur(period);
    expect(hiveHighlight).toHaveBeenLastCalledWith(0);
  });

  it("wraps the full work title above its subtitle on a narrow phone", () => {
    vi.stubGlobal("innerWidth", 320);
    const ink = vi.fn();
    const context = new Proxy(
      { fillText: ink, measureText: (s: string) => ({ width: s.length * 9 }) },
      { get: (target, key) => Reflect.get(target, key) ?? (() => {}) },
    );
    vi.mocked(HTMLCanvasElement.prototype.getContext).mockImplementation(
      (() => context) as unknown as typeof HTMLCanvasElement.prototype.getContext,
    );
    const heading = "Check the operating system on the Fleet machine";
    render(<Canvas view={{ key: "work", heading, wrapHeading: true, subtitle: "Completed" }} />);
    const output = ink.mock.calls.map(([text, , y]) => ({ text, y }));
    const first = output.findIndex(({ text }) => heading.startsWith(text) && text.startsWith("Check"));
    const sub = output.findIndex(({ text }) => text === "Completed");
    const title = output.slice(first, sub);
    expect(title.length).toBeGreaterThan(1);
    expect(title.map(({ text }) => text).join(" ")).toBe(heading);
    expect(title.at(-1)!.y).toBeLessThan(output[sub]!.y);
  });

  it("reveals a work reference only on request and never renders the diagnostic", () => {
    Object.defineProperties(HTMLDialogElement.prototype, {
      showModal: {
        configurable: true,
        value() {
          this.setAttribute("open", "");
        },
      },
      close: {
        configurable: true,
        value() {
          this.removeAttribute("open");
        },
      },
    });
    const error = Object.assign(
      new Error("internal machine address: private.example"),
      { errorId: "ERR-0ab12c" },
    );
    const failure = problem(
      error,
      "Meli couldn’t finish this work.",
    ) as MeliFailure;
    render(
      <Canvas
        view={{
          key: "work",
          heading: "Work",
          entries: [{ title: failure.message, failure }],
        }}
      />,
    );
    const control = screen.getByRole("button", { name: /Error details/ });
    expect(document.body.textContent).not.toMatch(/private.example|ERR-0ab12c/);
    act(() => control.focus());
    fireEvent.click(control);
    expect(screen.getByRole("dialog").textContent).toContain(
      "Contact Meli support",
    );
    expect(screen.getByRole("dialog").textContent).toContain("ERR-0ab12c");
    expect(document.body.innerHTML).not.toContain("private.example");
    fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(control);
  });
  it("owns wheel input over text and controls, clamps both ends, and keeps the framebuffer throughout a scroll", () => {
    const view = session(100);
    const { container, unmount } = render(<Canvas view={view} />);
    const position = view.position!;
    const canvas = container.querySelector("canvas")!;
    const dimensions = new MutationObserver(() => {});
    dimensions.observe(canvas, {
      attributes: true,
      attributeFilter: ["width", "height"],
    });
    const writes = vi.spyOn(history, "replaceState");
    const first = screen.getByRole("button", { name: "Record 1 · Open" });
    act(() => {
      expect(wheel(first, -800).defaultPrevented).toBe(true);
      expect(offset(position)).toBe(0);
      for (let i = 0; i < 25; i++) wheel(first, 2, { deltaMode: 1 });
    });
    expect(offset(position)).toBe(800);
    act(() => {
      wheel(canvas, 1e6);
    });
    const end = offset(position);
    expect(end).toBeGreaterThan(800);
    act(() => {
      expect(wheel(canvas, 500).defaultPrevented).toBe(true);
    });
    expect(offset(position)).toBe(end);
    act(() => {
      expect(wheel(canvas, 100, { ctrlKey: true }).defaultPrevented).toBe(
        false,
      );
      document.body.dispatchEvent(
        new KeyboardEvent("keydown", { bubbles: true, key: "PageUp" }),
      );
    });
    const readerPosition = offset(position);
    expect(readerPosition).toBeLessThan(end);
    expect(dimensions.takeRecords()).toEqual([]);
    dimensions.disconnect();
    expect(writes).not.toHaveBeenCalled();
    unmount();
    render(<Canvas view={view} />);
    expect(offset(position)).toBe(readerPosition);
  });

  it("moves only the receipt on a one-finger swipe starting on an action, and ignores text editing keys", () => {
    const view = session(80);
    const { container } = render(<Canvas view={view} />);
    const surface = container.querySelector(".contour")! as HTMLElement;
    surface.setPointerCapture = vi.fn();
    const first = screen.getByRole("button", { name: "Record 1 · Open" });
    pointer(first, "pointerdown", 570);
    pointer(first, "pointermove", 550);
    expect(surface.setPointerCapture).toHaveBeenCalledWith(11);
    pointer(surface, "pointermove", 150);
    pointer(surface, "pointerup", 150);
    expect(offset(view.position!)).toBe(420);
    const input = screen.getByRole("textbox");
    act(() =>
      input.dispatchEvent(
        new KeyboardEvent("keydown", { bubbles: true, key: "Home" }),
      ),
    );
    expect(offset(view.position!)).toBe(420);
    act(() =>
      document.body.dispatchEvent(
        new KeyboardEvent("keydown", { bubbles: true, key: "Home" }),
      ),
    );
    expect(offset(view.position!)).toBe(0);
    expect(view.entries![1]!.action).not.toHaveBeenCalled();
  });

  it("absorbs boundary gestures on a short canvas without hiding its heading", () => {
    const view = session(2);
    const { container } = render(<Canvas view={view} />);
    const canvas = container.querySelector("canvas")!;
    act(() => {
      expect(wheel(canvas, 2000).defaultPrevented).toBe(true);
    });
    expect(offset(view.position!)).toBe(0);
  });
});
