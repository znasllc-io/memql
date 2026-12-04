import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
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
    button: 0,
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
      {
        measureText: (s: string) => ({ width: s.length * 8 }),
        createLinearGradient: () => ({ addColorStop: noop }),
      },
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

  it("restores unsent work to its own rail entry and seeds the composer only once", () => {
    const first = { ...session(0), key: "first", draftSeed: "First idea", focusComposer: true };
    const other = { ...session(0), key: "other" };
    const { rerender, unmount } = render(<Canvas view={first} />);
    const input = () => screen.getByRole("textbox", { name: "Ask the agent" }) as HTMLInputElement;
    expect(input().value).toBe("First idea");
    fireEvent.change(input(), { target: { value: "Finish the first idea" } });
    rerender(<Canvas view={other} />);
    expect(input().value).toBe("");
    fireEvent.change(input(), { target: { value: "Other work" } });
    unmount();
    const restored = render(<Canvas view={first} />);
    expect(input().value).toBe("Finish the first idea");
    expect(document.activeElement).not.toBe(input());
    expect(first.ask).not.toHaveBeenCalled();
    fireEvent.keyDown(input(), { key: "Enter" });
    expect(first.ask).toHaveBeenCalledExactlyOnceWith("Finish the first idea");
    restored.rerender(<Canvas view={other} />);
    expect(input().value).toBe("Other work");
    restored.rerender(<Canvas view={first} />);
    expect(input().value).toBe("");
  });

  it.each([320, 1440])(
    "paints every status above a single-status Hive list at %ipx",
    (width) => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("matchMedia", () => ({ matches: false }));
      const labels = ["Finished", "In progress", "Needs attention", "Planned"];
      const calls = new Map<string, { x: number; y: number }>();
      const ctx = document.createElement("canvas").getContext("2d")!;
      ctx.createLinearGradient = () => ({ addColorStop() {} });
      ctx.fillText = (label: string, x: number, y: number) => {
        calls.set(label, { x, y });
      };
      const invoke = vi.fn();
      const view: CanvasView = {
        key: "december",
        heading: "December 2026",
        subtitle: "Four work cells",
        hive: true,
        actions: [{ label: "Apps", invoke }],
        entries: [
          {
            key: "w1",
            title: "Review",
            status: 2,
            hiveKind: "cell",
            action: invoke,
          },
        ],
      };
      const { rerender } = render(<Canvas view={view} />);
      const legend = screen.getByRole("list", { name: "Work status legend" });
      expect([...legend.children].map((item) => item.textContent)).toEqual(
        labels,
      );
      const button = screen.getByRole("button", { name: "Apps" });
      const buttonTop = parseFloat(screen.getByRole("toolbar", { name: "Work actions" }).style.top) + parseFloat(button.style.top);
      const buttonBottom = buttonTop + parseFloat(button.style.height);
      const rowTop = parseFloat(
        screen.getByRole("button", { name: "Review · Open" }).style.top,
      );
      expect(buttonTop).toBeGreaterThan(calls.get("Four work cells")!.y + 15);
      for (const label of labels) {
        const { x, y } = calls.get(label)!;
        expect(y).toBeGreaterThan(buttonBottom + 10);
        expect(y).toBeLessThan(rowTop - 8);
        expect(x + ctx.measureText(label).width).toBeLessThan(width);
      }
      fireEvent.click(button);
      expect(invoke).toHaveBeenCalledOnce();
      rerender(
        <Canvas
          view={{ ...view, entries: [], emptyHive: { start: invoke } }}
        />,
      );
      expect(
        screen.getByRole("list", { name: "Work status legend" }).children,
      ).toHaveLength(4);
    },
  );

  it("focuses a period from its row and overlays hover tools without moving the mesh", () => {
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
    expect(
      screen.queryByRole("button", { name: "Hive camera controls" }),
    ).toBeNull();
    const initialBounds = mesh.style.cssText;
    fireEvent.pointerOver(mesh, { pointerType: "mouse" });
    for (const name of ["Zoom 3D model in", "Zoom 3D model out"]) {
      const button = screen.getByRole("button", { name });
      expect(mesh.contains(button)).toBe(true);
      expect(parseFloat(button.style.left)).toBeGreaterThanOrEqual(0);
      expect(
        parseFloat(button.style.left) + parseFloat(button.style.width),
      ).toBeLessThanOrEqual(parseFloat(mesh.style.width));
    }
    expect(mesh.style.cssText).toBe(initialBounds);
    fireEvent.pointerOut(mesh, { pointerType: "mouse" });
    expect(
      screen.queryByRole("button", { name: "Zoom 3D model in" }),
    ).toBeNull();
    const period = screen.getByRole("button", { name: /December · Open/ });
    fireEvent.focus(period);
    expect(hiveHighlight).toHaveBeenLastCalledWith(2);
    fireEvent.blur(period);
    expect(hiveHighlight).toHaveBeenLastCalledWith(0);
  });

  it("keeps review controls on the work receipt while it scrolls and Hive stays reachable", () => {
    vi.stubGlobal("innerWidth", 320);
    const observe = vi.fn(),
      disconnect = vi.fn();
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe = observe;
        disconnect = disconnect;
      },
    );
    const view = session(30),
      home = vi.fn(),
      approve = vi.fn();
    view.hiveHome = { label: "Hive overview", invoke: home };
    view.entries!.splice(12, 0, {
      title: "",
      inline: {
        id: "plan-A",
        content: (
          <section aria-label="Work execution plan">
            <button onClick={approve}>Approve with passkey</button>
          </section>
        ),
      },
    });
    const { unmount } = render(<Canvas view={view} />);
    const button = screen.getByRole("button", { name: "Approve with passkey" });
    const viewport = button.closest(".receipt-inline-viewport") as HTMLElement;
    expect(viewport).toBeTruthy();
    expect(button.closest("dialog, .review-layer")).toBeNull();
    const before = viewport.style.getPropertyValue("--receipt-y");
    act(() => {
      wheel(viewport, 660);
    });
    expect(viewport.style.getPropertyValue("--receipt-y")).not.toBe(before);
    expect(screen.getByRole("button", { name: "Approve with passkey" })).toBe(
      button,
    );
    fireEvent.click(button);
    expect(approve).toHaveBeenCalledOnce();
    fireEvent.click(screen.getByRole("button", { name: "Hive overview" }));
    expect(home).toHaveBeenCalledOnce();
    unmount();
    expect(disconnect).toHaveBeenCalled();
  });

  it("moves between visible Hive work groups without paging the model or the header", () => {
    const count = 127;
    const position: CanvasPosition = {};
    const reveal = vi.fn(
      async (_from: number, _to: number, _signal: AbortSignal) => {},
    );
    const view: CanvasView = {
      key: "hive-list",
      heading: "Your Hive",
      hive: true,
      position,
      hiveList: {
        count,
        reveal,
        entry: (i) => ({ title: "Work " + (i + 1), action: vi.fn() }),
      },
      hiveMap: {
        items: [{ key: "w1", hiveKind: "cell", status: 1 }],
        open: vi.fn(),
      },
    };
    const { container, rerender } = render(<Canvas view={view} />);
    const marker = screen.getByRole("scrollbar", { name: "Work list position" });
    const ctx = document.createElement("canvas").getContext("2d")!;
    const rect = vi.fn<CanvasRenderingContext2D["fillRect"]>();
    const arc = vi.fn<CanvasRenderingContext2D["arc"]>();
    ctx.fillRect = rect;
    ctx.arc = arc;
    const center = parseFloat(marker.style.left) + parseFloat(marker.style.width) / 2;
    const hasFocusTick = () => rect.mock.calls.some(([x, , w, h]) => x === center - 15 && w === 7 && h === 2);
    expect(
      screen.queryByRole("button", { name: /Next page|Previous page/i }),
    ).toBeNull();
    const firstLabel = marker.getAttribute("aria-valuetext");
    expect(firstLabel).toMatch(/^1–\d+ of 127$/);
    const plot = screen.getByRole("group", { name: "3D Hive camera" });
    const bounds = plot.style.cssText;
    const canvas = container.querySelector("canvas")!;
    act(() => {
      wheel(canvas, 120, { clientX: 30, clientY: 15 });
      wheel(canvas, 120, {
        clientX: parseFloat(plot.style.left) + 10,
        clientY: parseFloat(plot.style.top) + 10,
      });
    });
    expect(marker.getAttribute("aria-valuetext")).toBe(firstLabel);
    act(() => {
      wheel(marker, 100);
      wheel(marker, 100);
      wheel(marker, 100);
    });
    expect(marker.getAttribute("aria-valuenow")).toBe("1");
    expect(hasFocusTick()).toBe(false);
    expect(plot.style.cssText).toBe(bounds);
    fireEvent.keyDown(marker, { key: "End" });
    expect(hasFocusTick()).toBe(true);
    expect(arc.mock.calls.filter(([x]) => x === center).every(([, , r]) => r <= 4)).toBe(true);
    expect(marker.getAttribute("aria-valuetext")).toMatch(/127 of 127$/);
    expect(
      screen.getByRole("button", { name: "Work 127 · Open" }),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Work 1 · Open" })).toBeNull();
    const last = reveal.mock.lastCall!;
    expect(last[1]).toBe(count);
    fireEvent.keyDown(marker, { key: "Home" });
    expect(last[2].aborted).toBe(true);
    expect(marker.getAttribute("aria-valuetext")).toBe(firstLabel);
    rerender(
      <Canvas view={{ ...view, hiveList: { ...view.hiveList!, count: 1 } }} />,
    );
    expect(
      screen.queryByRole("scrollbar", { name: "Work list position" }),
    ).toBeNull();
    rect.mockClear();
    rerender(<Canvas view={view} />);
    expect(screen.getByRole("scrollbar", { name: "Work list position" })).toBeTruthy();
    expect(hasFocusTick()).toBe(false);
  });

  it.each([
    [1440, 900],
    [390, 844],
    [667, 375],
  ])(
    "shares the Hive's title, subtitle and action spacing at %i × %i",
    (width, height) => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("innerHeight", height);
      const ink = vi.fn();
      const ctx = new Proxy(
        {
          fillText: ink,
          measureText: (s: string) => ({ width: s.length * 7 }),
          createLinearGradient: () => ({ addColorStop() {} }),
        },
        { get: (target, key) => Reflect.get(target, key) ?? (() => {}) },
      );
      vi.mocked(HTMLCanvasElement.prototype.getContext).mockImplementation(
        (() => ctx) as unknown as typeof HTMLCanvasElement.prototype.getContext,
      );
      const action = (label: string) => ({ label, invoke: vi.fn() });
      const view = {
        key: "home",
        heading: "Your Hive",
        subtitle: "Subtitle",
        actions: [action("Action")],
      };
      const { rerender } = render(
        <Canvas view={{
          ...view,
          hiveToolbar: {
            mode: "hive",
            setMode: vi.fn(),
            utilities: [action("Apps"), action("Settings")],
          },
        }} />,
      );
      const y = (label: string) => {
        const call = ink.mock.calls.findLast(([text]) => text === label);
        expect(call, label).toBeDefined();
        return Number(call![2]);
      };
      const hive = [y("Your Hive"), y("Subtitle"), y("Action")];
      for (const heading of ["Available apps", "Settings"]) {
        ink.mockClear();
        const group = heading === "Settings" ? "Appearance" : "Apps 1–6";
        rerender(
          <Canvas view={{
            ...view,
            key: heading,
            heading,
            hiveHome: action("Your Hive"),
            secondaryActions: [action(heading === "Settings" ? "Apps" : "Settings")],
            entries: [{ title: group, kind: "section" }],
          }} />,
        );
        expect([y(heading), y("Subtitle"), y("Action")]).toEqual(hive);
        expect(y(group) - y("Action")).toBeGreaterThan(40);
      }
    },
  );

  it("wraps the full work title above its subtitle on a narrow phone", () => {
    vi.stubGlobal("innerWidth", 320);
    const ink = vi.fn();
    const context = new Proxy(
      { fillText: ink, measureText: (s: string) => ({ width: s.length * 9 }) },
      { get: (target, key) => Reflect.get(target, key) ?? (() => {}) },
    );
    vi.mocked(HTMLCanvasElement.prototype.getContext).mockImplementation(
      (() =>
        context) as unknown as typeof HTMLCanvasElement.prototype.getContext,
    );
    const heading = "Check the operating system on the Fleet machine";
    render(
      <Canvas
        view={{
          key: "work",
          heading,
          wrapHeading: true,
          subtitle: "Completed",
        }}
      />,
    );
    const output = ink.mock.calls.map(([text, , y]) => ({ text, y }));
    const first = output.findIndex(
      ({ text }) => heading.startsWith(text) && text.startsWith("Check"),
    );
    const sub = output.findIndex(({ text }) => text === "Completed");
    const title = output.slice(first, sub);
    expect(title.length).toBeGreaterThan(1);
    expect(title.map(({ text }) => text).join(" ")).toBe(heading);
    expect(title.at(-1)!.y).toBeLessThan(output[sub]!.y);
  });

  it("opens a historical failure in Notifications only on request", () => {
    const internal = Object.assign(new Error("private.example"), {
      errorId: "ERR-0ab12c",
    });
    const failure = problem(
      internal,
      "Meli couldn’t finish this work.",
    ) as MeliFailure;
    const inspect = vi.fn(),
      reportNotice = vi.fn();
    render(
      <Canvas
        view={{
          key: "work",
          heading: "Work",
          viewNotifications: inspect,
          reportNotice,
          entries: [{ title: failure.message, failure }],
        }}
      />,
    );
    expect(reportNotice).not.toHaveBeenCalled();
    expect(document.body.textContent).not.toMatch(/private.example|ERR-0ab12c/);
    fireEvent.click(
      screen.getByRole("button", { name: /View error in Notifications/ }),
    );
    expect(inspect).toHaveBeenCalledWith(failure);
    expect(screen.queryByRole("dialog")).toBeNull();
  });
  it.each([320, 390, 1440])(
    "keeps the shared view switch beneath the right-aligned time rail at %ipx",
    (width) => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("matchMedia", () => ({ matches: false }));
      const ctx = document.createElement("canvas").getContext("2d")!;
      ctx.createLinearGradient = () => ({ addColorStop() {} });
      const view: CanvasView = {
        key: "shared",
        heading: "December",
        subtitle: "Work in December",
        hive: true,
        hiveHome: {label:"Your Hive",invoke:vi.fn()},
        hiveDepth: {
          active: 1,
          stops: ["Hive", "Year", "Month", "Week", "Day", "Hour"].map(
            (label) => ({ label, value: label }),
          ),
          select: vi.fn(),
        },
        hiveToolbar: {
          mode: "hive",
          setMode: vi.fn(),
          utilities: [{ label: "Settings", invoke: vi.fn() }],
        },
        actions: [{ label: "Today", invoke: vi.fn() }],
        hiveMap: {
          items: [{ key: "w", hiveKind: "cell", status: 1 }],
          open: vi.fn(),
        },
      };
      const { rerender } = render(<Canvas view={view} />);
      const rail = screen.getByRole("slider", { name: "Hive depth" });
      const calendar = screen.getByRole("button", { name: "Calendar view" });
      const region = screen.getByRole("toolbar", { name: "Work actions" });
      expect(screen.queryByRole("button",{name:"Your Hive"})).toBeNull();
      expect(screen.queryByRole("button",{name:"Hive overview"})).toBeNull();
      const before = [calendar, region, rail].map((e) =>
        e.getAttribute("style"),
      );
      expect(parseFloat(calendar.style.top)).toBeGreaterThanOrEqual(
        parseFloat(rail.style.top) + parseFloat(rail.style.height),
      );
      expect(
        parseFloat(calendar.style.left) + parseFloat(calendar.style.width),
      ).toBeCloseTo(parseFloat(rail.style.left) + parseFloat(rail.style.width));
      rerender(
        <Canvas
          view={{
            ...view,
            hive: false,
            hiveMap: undefined,
            subtitle: undefined,
            entries: [{ title: "Work scheduled this month" }],
            hiveToolbar: { ...view.hiveToolbar!, mode: "calendar" },
          }}
        />,
      );
      expect(
        [calendar, region, rail].map((e) => e.getAttribute("style")),
      ).toEqual(before);
      expect(screen.queryByRole("button",{name:"Your Hive"})).toBeNull();
      expect(calendar.getAttribute("aria-pressed")).toBe("true");
      expect(
        screen.queryByRole("list", { name: "Work status legend" }),
      ).toBeNull();
      expect(
        screen.queryByRole("group", { name: "3D Hive camera" }),
      ).toBeNull();
      expect(screen.getByText(/Work scheduled this month/)).toBeTruthy();
    },
  );
  it.each([320, 1280])(
    "renders generated choices with staged appearance and reachable feedback at %ipx",
    (width) => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("matchMedia", () => ({ matches: false }));
      const ctx = document.createElement("canvas").getContext("2d")!;
      ctx.createLinearGradient = () => ({ addColorStop() {} });
      let captionY = 0;
      ctx.fillText = (value, _x, y) => { if (value === "Choices") captionY = y; };
      const option = vi.fn(),
        headerToggle = vi.fn(),
        feedback = vi.fn();
      const view: CanvasView = {
        key: "utility",
        heading: "Workspace",
        subtitle: "Select a preference.",
        ask: vi.fn(),
        appearance: { night: true, toggle: headerToggle },
        receipt: { anchor: "options" },
        feedbackHeading: {label: "Choices", detail: "2 total", announcement: "Choices, 2 total"},
        entries: [
          {
            title: "Appearance",
            anchor: "options",
            choices: {
              layout: "grid",
              items: [
                {
                  id: "a",
                  title: "Automatic",
                  detail: "Follow the appearance of this device.",
                  selected: true,
                  action: option,
                },
                {
                  id: "b",
                  title: "Light",
                  detail: "Use warm paper and dark ink.",
                  selected: false,
                  action: option,
                },
              ],
            },
          },
          {
            title: "",
            controls: {
              actions: [
                { label: "Save", emphasis: "primary", invoke: vi.fn() },
                { label: "Cancel", invoke: vi.fn() },
              ],
            },
          },
        ],
        feedbackActions: ["like", "dislike", "regenerate"].map((glyph) => ({
          glyph,
          label: glyph + " visual",
          invoke: feedback,
        })),
      };
      render(<Canvas view={view} />);
      const options = screen.getByRole("button", { name: "Layout feedback options", expanded: false });
      const controls = screen.getByRole("group", { name: "Work controls" });
      const save = within(controls).getByRole("button", { name: "Save" });
      const cancel = within(controls).getByRole("button", { name: "Cancel" });
      expect(screen.queryByRole("toolbar")).toBeNull();
      expect(parseFloat(save.style.height)).toBe(44);
      expect(parseFloat(cancel.style.left)).toBeGreaterThan(
        parseFloat(save.style.left),
      );
      const savedBounds = save.getAttribute("style");
      const optionsBounds = options.getAttribute("style");
      act(() => options.focus());
      expect(screen.queryByRole("group", { name: "View feedback" })).toBeNull();
      fireEvent.click(options);
      const group = screen.getByRole("group", { name: "View feedback" });
      const regen = within(group).getByRole("button", { name: "regenerate visual" });
      expect(options.getAttribute("style")).toBe(optionsBounds);
      expect(options.getAttribute("aria-controls")).toBe(group.id);
      expect(parseFloat(options.style.top) + 22).toBe(captionY);
      expect(screen.getByRole("status").textContent).toContain("Choices, 2 total");
      const firstChoice = screen.getByRole("button", { name: "Automatic" });
      expect(parseFloat(regen.style.top) + 44).toBeLessThanOrEqual(parseFloat(firstChoice.style.top));
      expect(parseFloat(regen.style.top)).toBe(parseFloat(options.style.top) + (width === 320 ? 44 : 0));
      expect(save.getAttribute("style")).toBe(savedBounds);
      fireEvent.click(
        within(group).getByRole("button", { name: "regenerate visual" }),
      );
      expect(feedback).toHaveBeenCalledOnce();
      expect(
        screen
          .getByRole("button", { name: "Automatic", pressed: true })
          .getAttribute("aria-description"),
      ).toContain("Follow the appearance");
      fireEvent.click(
        screen.getByRole("button", { name: "Light", pressed: false }),
      );
      expect(option).toHaveBeenCalledOnce();
      fireEvent.click(screen.getByRole("button", { name: "Light appearance" }));
      expect(headerToggle).toHaveBeenCalledOnce();
    },
  );
  it.each([
    [320, 568],
    [667, 375],
  ])(
    "reveals offscreen batch controls with keyboard and touch on a %i×%i receipt",
    (width, height) => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("innerHeight", height);
      vi.stubGlobal("matchMedia", (query: string) => ({
        matches: query === "(hover: none)",
      }));
      const ctx = document.createElement("canvas").getContext("2d")!;
      ctx.createLinearGradient = () => ({ addColorStop() {} });
      const next = vi.fn(),
        feedback = vi.fn();
      const view = session(0);
      view.entries = [
        { title: "Apps 1–10", anchor: "work", kind: "section" },
        ...Array.from({ length: 10 }, (_, i) => ({
          title: "First batch " + i,
          action: vi.fn(),
        })),
        { title: "", kind: "divider" },
        { title: "Apps 11–20", anchor: "late", kind: "section" },
        ...Array.from({ length: 10 }, (_, i) => ({
          title: "Second batch " + i,
          action: vi.fn(),
        })),
        {
          title: "",
          controls: {
            actions: [
              { label: "Previous 10", invoke: vi.fn() },
              { label: "Next 10", invoke: next },
            ],
          },
        },
      ];
      view.feedbackActions = ["like", "dislike", "regenerate"].map((glyph) => ({
        label: glyph,
        glyph,
        invoke: feedback,
      }));
      render(<Canvas view={view} />);
      const pinned = screen.getByRole("button", { name: "Layout feedback options" });
      const pinnedBounds = pinned.getAttribute("style");
      const pager = screen.getByRole("button", { name: "Next 10" });
      expect(pager.style.width).toBe("1px");
      act(() => pager.focus());
      expect(parseFloat(pager.style.width)).toBeGreaterThan(44);
      expect(offset(view.position!)).toBeGreaterThan(500);
      fireEvent.click(pager);
      expect(next).toHaveBeenCalledOnce();
      act(() => pager.blur());
      act(() => wheel(document.querySelector(".contour")!, 10000));
      const expand = screen.getByRole("button", {
        name: "Layout feedback options",
      });
      expect(expand.getAttribute("style")).toBe(pinnedBounds);
      expect(parseFloat(expand.style.height)).toBe(44);
      const scrolled = offset(view.position!);
      act(() => expand.focus());
      expect(offset(view.position!)).toBe(scrolled);
      expect(screen.queryByRole("button", { name: "like" })).toBeNull();
      const bounds = pager.getAttribute("style");
      const touchY = parseFloat(expand.style.top) + 22;
      pointer(expand, "pointerdown", touchY);
      pointer(expand, "pointerup", touchY);
      expect(screen.getByRole("button", { name: "Layout feedback options" })).toBe(
        expand,
      );
      fireEvent.click(expand, { detail: 1 });
      expect(feedback).not.toHaveBeenCalled();
      const like = screen.getByRole("button", { name: "like" });
      expect(parseFloat(like.style.top) + 44).toBeLessThanOrEqual(parseFloat(pager.style.top));
      expect(pager.getAttribute("style")).toBe(bounds);
      fireEvent.click(like);
      expect(feedback).toHaveBeenCalledOnce();
    },
  );
  it("opens the options only by activation, preserves their order and restores focus on Escape", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    const ctx = document.createElement("canvas").getContext("2d")!;
    ctx.createLinearGradient = () => ({ addColorStop() {} });
    const vote = vi.fn();
    const view: CanvasView = {
      key: "results", heading: "Work", entries: [{ title: "Release", action: vi.fn() }],
      feedbackActions: ["bookmark", "like", "dislike", "regenerate"].map((glyph, i) => ({
        label: ["Set as default", "Like visual", "Dislike visual", "Regenerate visual"][i]!,
        glyph, invoke: vote,
      })),
    };
    render(<Canvas view={view} />);
    const surface = document.querySelector(".contour")!;
    const options = screen.getByRole("button", { name: "Layout feedback options" });
    const favorite = () => screen.queryByRole("button", { name: "Set as default" });
    fireEvent.pointerMove(options, { pointerType: "mouse" });
    act(() => options.focus());
    expect(favorite()).toBeNull();
    fireEvent.click(options, { detail: 0 });
    expect(vote).not.toHaveBeenCalled();
    const group = screen.getByRole("group", { name: "View feedback" });
    expect(surface.querySelector("[title], svg title, [role=tooltip]")).toBeNull();
    const actions = within(group).getAllByRole("button");
    expect(actions.map(a => a.textContent)).toEqual(["Set as default", "Like visual", "Dislike visual", "Regenerate visual"]);
    for (const [i, button] of actions.entries()) {
      expect(parseFloat(button.style.width)).toBeGreaterThanOrEqual(44);
      expect(parseFloat(button.style.height)).toBeGreaterThanOrEqual(44);
      if (i) expect(parseFloat(button.style.left)).toBeGreaterThan(parseFloat(actions[i - 1]!.style.left));
    }
    act(() => actions[0]!.focus());
    fireEvent.keyDown(actions[0]!, { key: "Escape" });
    expect(favorite()).toBeNull();
    expect(document.activeElement).toBe(options);
    fireEvent.click(options);
    fireEvent.click(options);
    expect(favorite()).toBeNull();
    fireEvent.click(options);
    fireEvent.click(surface);
    expect(favorite()).toBeNull();
    expect(vote).not.toHaveBeenCalled();
  });
  it.each(["Apps","Settings"])("places Search, Your Hive and the peer in one ordered content shelf on %s", (name) => {
    vi.stubGlobal("innerWidth",350);
    vi.stubGlobal("innerHeight",568);
    const peerName = name === "Apps" ? "Settings" : "Apps";
    const openHive = vi.fn(), openPeer = vi.fn(), find = vi.fn();
    const view:CanvasView = {
      ...session(50), heading:name, subtitle:"Choose an item.",
      actions:[{label:"Search",invoke:find}],
      secondaryActions:[{label:peerName,invoke:openPeer}],
      hiveHome:{label:"Your Hive",invoke:openHive},
    };
    const {container} = render(<Canvas view={view}/>);
    const shelf = screen.getByRole("toolbar",{name:"Work actions"});
    expect(within(shelf).getAllByRole("button").map(a=>a.textContent)).toEqual(["Search","Your Hive",peerName]);
    const utility = within(shelf).getByRole("group",{name:"Workspace navigation"});
    const hive = within(utility).getByRole("button",{name:"Your Hive"});
    const peer = within(utility).getByRole("button",{name:peerName});
    const search = within(shelf).getByRole("button",{name:"Search"});
    expect(screen.queryByRole("button",{name:"Hive overview"})).toBeNull();
    expect(screen.queryByRole("group",{name:"Workspace view"})).toBeNull();
    expect(parseFloat(shelf.style.top)).toBeGreaterThan(62);
    expect(shelf.style.height).toBe("42px");
    expect(parseFloat(hive.style.left) - parseFloat(search.style.left) - parseFloat(search.style.width))
      .toBeGreaterThan(parseFloat(peer.style.left) - parseFloat(hive.style.left) - parseFloat(hive.style.width));
    fireEvent.click(hive);
    fireEvent.click(peer);
    expect(openHive).toHaveBeenCalledOnce();
    expect(openPeer).toHaveBeenCalledOnce();
    const surf = container.querySelector(".contour") as HTMLElement;
    surf.setPointerCapture = vi.fn();
    const initialTop = parseFloat(shelf.style.top);
    pointer(search,"pointerdown",initialTop+22);
    pointer(search,"pointermove",initialTop-30);
    pointer(surf,"pointerup",initialTop-30);
    fireEvent.click(search,{detail:1});
    expect(find).not.toHaveBeenCalled();
    expect(offset(view.position!)).toBeGreaterThan(0);
    act(()=>wheel(search,400));
    expect(shelf.style.height).toBe("0px");
    expect(hive.style.height).toBe("0px");
    act(()=>hive.focus());
    expect(shelf.style.height).toBe("42px");
    expect(document.activeElement).toBe(hive);
  });
  it("pans overflowing work actions and opens the active menu without scrolling the receipt", () => {
    vi.stubGlobal("innerWidth",320);
    const ctx = document.createElement("canvas").getContext("2d")!;
    ctx.createLinearGradient = () => ({addColorStop() {}});
    const choose = vi.fn();
    const view:CanvasView = {...session(35),actions:[
      {label:"Search for a release",invoke:vi.fn()}, {label:"Another contextual action",invoke:vi.fn()},
    ],actionMenu:[{label:"Filter by pipeline",invoke:choose}],hiveHome:{label:"Your Hive",invoke:vi.fn()}};
    render(<Canvas view={view} />);
    const shelf = screen.getByRole("toolbar",{name:"Work actions"});
    const start = offset(view.position!);
    act(()=>wheel(shelf,80));
    expect(offset(view.position!)).toBe(start);
    const first = within(shelf).getByRole("button",{name:"Search for a release"});
    expect(parseFloat(first.style.left)).toBeLessThan(0);
    const menu = within(shelf).getByRole("button",{name:"Actions",expanded:false});
    act(()=>menu.focus());
    expect(menu.getAttribute("aria-haspopup")).toBe("menu");
    fireEvent.click(menu);
    expect(screen.queryByRole("toolbar")).toBeNull();
    const filter = screen.getByRole("button",{name:"Filter by pipeline"});
    expect(parseFloat(filter.style.left)).toBeGreaterThanOrEqual(19);
    expect(parseFloat(filter.style.left)+parseFloat(filter.style.width)).toBeLessThanOrEqual(301);
    fireEvent.click(filter);
    expect(choose).toHaveBeenCalledOnce();
    expect(screen.getByRole("toolbar")).toBeTruthy();
  });
  it("keeps a generated relationship diagram interactive and separated from choices on the same receipt", () => {
    const open = vi.fn();
    render(
      <Canvas
        view={{
          key: "work/diagram",
          heading: "Work",
          receipt: { anchor: "apps" },
          entries: [
            {
              title: "By area",
              anchor: "apps",
              diagram: {
                origin: "Apps",
                branches: [{ label: "Work", count: 2, sample: "Ask", open }],
              },
            },
            {
              title: "",
              choices: {
                layout: "stack",
                items: [{ id: "ask", title: "Ask", action: vi.fn() }],
              },
            },
          ],
        }}
      />,
    );
    const branch = screen.getByRole("button", { name: "Work · 2 records" });
    const choice = screen.getByRole("button", { name: "Ask" });
    expect(parseFloat(choice.style.top)).toBeGreaterThan(
      parseFloat(branch.style.top) + parseFloat(branch.style.height),
    );
    fireEvent.click(branch);
    expect(open).toHaveBeenCalledOnce();
  });
  it("routes workspace incidents to the bell without a banner, geometry change or global detail action", () => {
    const reportNotice = vi.fn();
    const view: CanvasView = {
      key: "hive",
      heading: "Your Hive",
      hive: true,
      ask: vi.fn(),
      viewNotifications: vi.fn(),
      reportNotice,
      hiveMap: {
        items: [{ key: "w", hiveKind: "cell", status: 1 }],
        open: vi.fn(),
      },
    };
    const { rerender } = render(<Canvas view={view} />);
    const plot = screen.getByRole("group", { name: "3D Hive camera" });
    const bounds = plot.getAttribute("style");
    const issue = new MeliFailure("Couldn’t read the Hive.", {
      error_id: "ERR-0ab12c",
    });
    rerender(<Canvas view={{ ...view, message: issue }} />);
    expect(reportNotice).toHaveBeenCalledWith(issue);
    expect(document.body.textContent).not.toContain(issue.message);
    expect(screen.queryByRole("button", { name: /Error details/ })).toBeNull();
    expect(plot.getAttribute("style")).toBe(bounds);
    rerender(<Canvas view={view} />);
    expect(plot.getAttribute("style")).toBe(bounds);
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
