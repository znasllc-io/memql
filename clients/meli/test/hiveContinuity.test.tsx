import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { CanvasView } from "../src/Canvas";
import { History, type HistoryCache } from "../src/runtime/history";

vi.mock("../src/Canvas", () => ({
  Canvas: ({ view }: { view: CanvasView }) => (
    <div>
      <canvas data-testid="canvas" />
      <input aria-label="Hive depth" type="range" />
      <span>{view.heading}</span>
    </div>
  ),
}));
afterEach(cleanup);

it("keeps the same canvas and keyboard focus across period changes", async () => {
  const cache: HistoryCache = { pages: new Map(), maps: new Map() };
  const request = vi.fn(async () => ({
    unit: "goal",
    buckets: [],
    rows: [],
    cells: [],
    cursor: "",
  }));
  const props = {
    cache,
    request,
    view: { key: "hive", heading: "" },
    push: vi.fn(),
    open: vi.fn(),
    hasWorkAccess: true,
  };
  const { rerender } = render(
    <History {...props} place={{ type: "time", path: [] }} />,
  );
  await screen.findByText("Your Hive");
  const canvas = screen.getByTestId("canvas");
  const slider = screen.getByRole("slider");
  slider.focus();
  rerender(<History {...props} place={{ type: "time", path: ["2026"] }} />);
  await screen.findByText("2026");
  await waitFor(() => expect(request.mock.calls.length).toBeGreaterThan(1));
  expect(screen.getByTestId("canvas")).toBe(canvas);
  expect(document.activeElement).toBe(slider);
});
