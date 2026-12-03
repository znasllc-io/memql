import { useState } from "react";
import {
  act,
  fireEvent,
  render,
  screen,
  cleanup,
} from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { HiveCamera } from "../src/hiveCamera";
import { HivePlot } from "../src/HivePlot";
import type { CanvasPosition } from "../src/navigation";

const plot = { x: 40, y: 100, w: 500, h: 200 };
const base = { centerX: 290, centerY: 200, scale: 10 };

function mount() {
  const paint = vi.fn(),
    open = vi.fn(() => true),
    pick = vi.fn(() => true),
    clear = vi.fn(),
    camera = new HiveCamera(paint);
  const position: CanvasPosition = {};
  camera.mount("day", plot, base, position);
  function Plot() {
    const [visible, show] = useState(false);
    const [pan, setPan] = useState(false);
    return (
      <HivePlot
        camera={camera}
        plot={plot}
        pan={pan}
        toolsVisible={visible}
        showTools={show}
        focusTool={() => {}}
        togglePan={() => setPan((v) => !v)}
        pick={pick}
        clear={clear}
        open={open}
      />
    );
  }
  render(<Plot />);
  const area = screen.getByRole("group", { name: "3D Hive camera" });
  area.setPointerCapture = vi.fn();
  area.getBoundingClientRect = () =>
    ({ left: plot.x, top: plot.y, width: plot.w, height: plot.h }) as DOMRect;
  return { camera, paint, open, position, area, pick, clear };
}
function pointer(
  el: Element,
  type: string,
  x: number,
  y: number,
  id = 1,
  input = "mouse",
  extra = {},
) {
  const e = new MouseEvent(type, {
    bubbles: true,
    clientX: x,
    clientY: y,
    ...extra,
  });
  Object.defineProperties(e, {
    pointerId: { value: id },
    pointerType: { value: input },
  });
  fireEvent(el, e);
}

afterEach(cleanup);
describe("Hive camera", () => {
  it("orbits or pans on a drag and opens only a tap at its actual canvas position", () => {
    const { area, camera, open, paint } = mount();
    pointer(area, "pointermove", 200, 160);
    expect(area.style.cursor).toBe("pointer");
    pointer(area, "pointerdown", 200, 170);
    expect(area.dataset.pointerFocus).toBe("true");
    expect(document.activeElement).toBe(area);
    pointer(area, "pointerup", 201, 171);
    expect(open).toHaveBeenCalledWith({ x: 201, y: 171 });
    const initial = camera.pose;
    pointer(area, "pointerdown", 130, 130);
    pointer(area, "pointermove", 180, 145);
    pointer(area, "pointerup", 180, 145);
    expect(area.setPointerCapture).toHaveBeenCalledWith(1);
    expect(camera.pose.angle).toBeGreaterThan(initial.angle);
    expect(camera.pose.elevation).toBeGreaterThan(initial.elevation);
    expect(camera.camera).toEqual(base);
    pointer(area, "pointerdown", 140, 140, 1, "mouse", { shiftKey: true });
    pointer(area, "pointermove", 160, 170, 1, "mouse", { shiftKey: true });
    pointer(area, "pointerup", 160, 170);
    expect(camera.camera).toEqual({
      ...base,
      centerX: base.centerX + 20,
      centerY: base.centerY + 30,
    });
    expect(paint).toHaveBeenCalledTimes(2);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("highlights the picked section on hover and touch, and clears it on exit or camera movement", () => {
    const { area, pick, clear, open } = mount();
    pointer(area, "pointermove", 155, 141);
    expect(pick).toHaveBeenLastCalledWith({ x: 155, y: 141 });
    pointer(area, "pointerout", 20, 20);
    expect(clear).toHaveBeenCalledTimes(1);
    pointer(area, "pointerdown", 160, 150, 1, "touch");
    expect(pick).toHaveBeenLastCalledWith({ x: 160, y: 150 });
    pointer(area, "pointermove", 195, 168, 1, "touch");
    expect(clear).toHaveBeenCalledTimes(2);
    pointer(area, "pointerup", 195, 168, 1, "touch");
    expect(open).not.toHaveBeenCalled();
  });

  it("reveals camera tools in the plot on hover and keeps them available while keyboard focus moves between the buttons", () => {
    const { area, open, camera } = mount();
    const zoom = () =>
      screen.queryByRole("button", { name: "Zoom 3D model in" });
    expect(zoom()).toBeNull();
    pointer(area, "pointerover", 80, 120);
    const button = zoom()!;
    pointer(button, "pointerdown", 80, 120);
    pointer(button, "pointerup", 80, 120);
    fireEvent.click(button);
    expect(camera.pose.zoom).toBe(1.25);
    expect(open).not.toHaveBeenCalled();
    pointer(area, "pointerout", 10, 20);
    expect(zoom()).toBeNull();
    act(() => area.focus());
    fireEvent.keyDown(area, { key: "Tab" });
    const target = zoom()!;
    act(() => target.focus());
    expect(zoom()).toBe(target);
    act(() => target.blur());
    expect(zoom()).toBeNull();
  });

  it("reveals touch tools after a drag or an empty-space tap; cell taps remain immediate, and tools dismiss on timeout or an outside touch", () => {
    vi.useFakeTimers();
    try {
      const { area, open } = mount();
      const fit = () =>
        screen.queryByRole("button", { name: "Fit Hive to view" });
      pointer(area, "pointerdown", 120, 140, 1, "touch");
      pointer(area, "pointerup", 120, 140, 1, "touch");
      expect(open).toHaveBeenCalledTimes(1);
      expect(fit()).toBeNull();
      pointer(area, "pointerdown", 120, 140, 1, "touch");
      pointer(area, "pointermove", 160, 140, 1, "touch");
      expect(fit()).toBeNull();
      pointer(area, "pointerup", 160, 140, 1, "touch");
      expect(fit()).not.toBeNull();
      expect(open).toHaveBeenCalledTimes(1);
      act(() => vi.advanceTimersByTime(3100));
      expect(fit()).toBeNull();
      open.mockReturnValue(false);
      pointer(area, "pointerdown", 120, 140, 1, "touch");
      pointer(area, "pointerup", 120, 140, 1, "touch");
      expect(fit()).not.toBeNull();
      pointer(document.body, "pointerdown", 20, 20, 1, "touch");
      expect(fit()).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("anchors the wheel and two-finger zoom, translates a touch pair, and never clicks after a pinch or cancellation", () => {
    const { area, camera, open } = mount();
    const initial = camera.pose;
    const wheel = new WheelEvent("wheel", {
      bubbles: true,
      cancelable: true,
      deltaY: -120,
      clientX: base.centerX,
      clientY: base.centerY,
    });
    fireEvent(area, wheel);
    expect(wheel.defaultPrevented).toBe(true);
    expect(camera.pose.zoom).toBeGreaterThan(initial.zoom);
    expect(camera.camera.centerX).toBeCloseTo(base.centerX);
    camera.reset();
    pointer(area, "pointerdown", 180, 180, 1, "touch");
    pointer(area, "pointerdown", 240, 180, 2, "touch");
    pointer(area, "pointermove", 300, 180, 2, "touch");
    expect(camera.pose.zoom).toBeCloseTo(2);
    const x = camera.camera.centerX,
      y = camera.camera.centerY;
    pointer(area, "pointermove", 190, 193, 1, "touch");
    pointer(area, "pointermove", 310, 193, 2, "touch");
    expect(camera.pose.zoom).toBeCloseTo(2);
    expect(camera.camera.centerX).toBeCloseTo(x + 10);
    expect(camera.camera.centerY).toBeCloseTo(y + 13);
    pointer(area, "pointerup", 190, 193, 1, "touch");
    pointer(area, "pointerup", 310, 193, 2, "touch");
    pointer(area, "pointerdown", 200, 190, 1, "touch");
    pointer(area, "pointercancel", 200, 190, 1, "touch");
    expect(open).not.toHaveBeenCalled();
  });

  it("supports focused keyboard navigation, remembers a goal view and fits it on demand", () => {
    const { camera, area, position } = mount();
    pointer(area, "pointerdown", 100, 140);
    pointer(area, "pointercancel", 100, 140);
    fireEvent.keyDown(area, { key: "ArrowRight" });
    expect(area.dataset.pointerFocus).toBeUndefined();
    fireEvent.keyDown(area, { key: "ArrowDown", shiftKey: true });
    fireEvent.keyDown(area, { key: "+" });
    const edited = camera.pose;
    camera.mount("year", plot, base, {});
    expect(camera.pose).not.toEqual(edited);
    camera.mount("day", plot, base, position);
    expect(camera.pose).toEqual(edited);
    for (let i = 0; i < 50; i++) fireEvent.keyDown(area, { key: "-" });
    expect(camera.camera.scale).toBeGreaterThan(0);
    fireEvent.keyDown(area, { key: "Home" });
    expect(camera.camera).toEqual(base);
  });
});
