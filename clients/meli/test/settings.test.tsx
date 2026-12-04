import { act, cleanup, render } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import { Settings } from "../src/Settings";
import { useAppearance } from "../src/appearance";

let surface: CanvasView;
vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => {
    surface = view;
    return null;
  },
}));
afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

it("shares the header appearance preference, follows device changes, and limits workspace settings to authorized users", () => {
  let dark = false;
  const media = new EventTarget();
  Object.defineProperty(media, "matches", { get: () => dark });
  vi.stubGlobal("matchMedia", () => media);
  localStorage.setItem("contour.appearance", "dark");
  function Header() {
    return <span>{useAppearance().night ? "Night" : "Day"}</span>;
  }
  const base = { key: "settings", heading: "" };
  const canvas = (workspaceSettings?: () => void) => (
    <>
      <Header />
      <Settings view={base} workspaceSettings={workspaceSettings} />
    </>
  );
  const { rerender, getByText } = render(canvas());
  const option = (name: string) =>
    surface.entries!.find((entry) => entry.title === name);
  expect(option("Workspace settings")).toBeUndefined();
  expect(option("Dark")?.detail).toBe("Selected");
  getByText("Night");
  act(() => option("Follow device")!.action!());
  expect(localStorage.getItem("contour.appearance")).toBeNull();
  getByText("Day");
  act(() => {
    dark = true;
    media.dispatchEvent(new Event("change"));
  });
  getByText("Night");
  expect(option("Follow device")?.detail).toBe("Selected");
  const open = vi.fn();
  rerender(canvas(open));
  act(() => option("Workspace settings")!.action!());
  expect(open).toHaveBeenCalledOnce();
  act(() => {
    localStorage.setItem("contour.appearance", "light");
    window.dispatchEvent(
      new StorageEvent("storage", { key: "contour.appearance" }),
    );
  });
  getByText("Day");
  expect(option("Light")?.detail).toBe("Selected");
});
