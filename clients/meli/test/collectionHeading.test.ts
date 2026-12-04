import { describe, expect, it, vi } from "vitest";
import {
  collectionHeading,
  drawCollectionHeading,
} from "../src/collectionHeading";

describe("generated collection headings", () => {
  it.each([
    [false, 0, 22, 22, "Apps", "22 total"],
    [false, 0, 0, 0, "Apps", "None available"],
    [false, 0, 8, 22, "Apps", "1–8 of 22"],
    [false, 21, 22, 22, "Apps", "22 of 22"],
    [true, 0, 1, 1, "Search results", "1 match"],
    [true, 0, 0, 0, "Search results", "No matches"],
    [true, 0, 3, 3, "Search results", "3 matches"],
    [true, 3, 6, 8, "Search results", "4–6 of 8"],
  ] as const)(
    "describes the visible range (%s, %i, %i, %i)",
    (filtered, from, to, total, label, detail) => {
      expect(collectionHeading("Apps", filtered, from, to, total)).toEqual({
        label,
        detail,
        announcement: label + ", " + detail,
      });
    },
  );

  it("draws the label, dot and count on one baseline inside the available width", () => {
    const c = {
      save: vi.fn(),
      restore: vi.fn(),
      beginPath: vi.fn(),
      fill: vi.fn(),
      fillText: vi.fn(),
      arc: vi.fn(),
      measureText: (s: string) => ({ width: Array.from(s).length * 7 }),
    };
    const heading = collectionHeading(
      "Organization memberships",
      false,
      0,
      3,
      3,
    );
    drawCollectionHeading(
      c as unknown as CanvasRenderingContext2D,
      heading,
      10,
      120,
      150,
      { fg: "ink", muted: "soft" },
    );
    const [[label, x, y], [count, countX, countY]] = c.fillText.mock.calls;
    expect(label).toMatch(/…$/);
    expect([x, y, count, countY]).toEqual([10, 120, "3 total", 120]);
    expect(c.arc.mock.calls[0][0]).toBeGreaterThan(
      x + c.measureText(label).width,
    );
    expect(countX + c.measureText(count).width).toBeLessThanOrEqual(160);
    expect(c.restore).toHaveBeenCalledOnce();
  });
});
