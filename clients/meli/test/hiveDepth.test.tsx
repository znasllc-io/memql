import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useState } from "react";
import { HiveDepthControl, type HiveDepth } from "../src/HiveDepth";

const stops = [
  { label: "Hive", value: "Your Hive" },
  { label: "Year", value: "2026" },
  { label: "Month", value: "December 2026" },
  { label: "Week", value: "Dec 1–6" },
  { label: "Day", value: "December 3" },
];
function mount() {
  const selected = vi.fn();
  function Control() {
    const [active, setActive] = useState(2);
    const [preview, setPreview] = useState<number | null>(null);
    const depth: HiveDepth = {
      stops,
      active,
      select(index) {
        selected(index);
        setActive(index);
      },
    };
    return (
      <HiveDepthControl
        box={{ x: 30, y: 50, w: 240, h: 44 }}
        depth={depth}
        preview={preview}
        setPreview={setPreview}
        setFocus={() => {}}
      />
    );
  }
  render(<Control />);
  const slider = screen.getByRole("slider", { name: "Hive depth" });
  slider.setPointerCapture = vi.fn();
  slider.getBoundingClientRect = () =>
    ({ left: 30, top: 50, width: 240, height: 44 }) as DOMRect;
  return { slider, selected };
}
function pointer(slider: Element, type: string, x: number) {
  const event = new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    button: 0,
    clientX: x,
  });
  Object.defineProperty(event, "pointerId", { value: 1 });
  fireEvent(slider, event);
}
afterEach(cleanup);

it("previews a dragged depth and navigates only to the detent where it is released", () => {
  const { slider, selected } = mount();
  pointer(slider, "pointerdown", 150);
  pointer(slider, "pointermove", 250);
  expect(slider.getAttribute("aria-valuetext")).toBe("Day · December 3");
  pointer(slider, "pointermove", 100);
  expect(selected).not.toHaveBeenCalled();
  pointer(slider, "pointerup", 100);
  expect(selected.mock.calls).toEqual([[1]]);
  pointer(slider, "pointerdown", 100);
  pointer(slider, "pointerup", 100);
  expect(selected.mock.calls).toEqual([[1]]);
});

it("cancels interrupted gestures, supports direct taps, and retains keyboard focus between selections", () => {
  const { slider, selected } = mount();
  pointer(slider, "pointerdown", 50);
  pointer(slider, "pointercancel", 50);
  expect(slider.getAttribute("aria-valuenow")).toBe("2");
  expect(selected).not.toHaveBeenCalled();
  pointer(slider, "pointerdown", 248);
  pointer(slider, "pointerup", 248);
  fireEvent.keyDown(slider, { key: "ArrowLeft" });
  fireEvent.keyDown(slider, { key: "Home" });
  expect(selected.mock.calls).toEqual([[4], [3], [0]]);
  expect(document.activeElement).toBe(slider);
});
