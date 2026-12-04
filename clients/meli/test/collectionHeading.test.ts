import { describe, expect, it, vi } from "vitest";
import {
  collectionHeading,
  drawCollectionHeading,
} from "../src/collectionHeading";

describe("generated collection headings", () => {
  it.each([
    [false, 0, 22, 22, "Apps", "22 total"],
    [false, 0, 0, 0, "Apps", "None available"],
    [false, 0, 0, 4, "Apps", "4 total"],
    [false, 0, 8, 22, "Apps", "1–8 of 22"],
    [false, 21, 22, 22, "Apps", "22 of 22"],
    [true, 0, 1, 1, "Search results", "1 match"],
    [true, 0, 0, 0, "Search results", "No matches"],
    [true, 0, 3, 3, "Search results", "3 matches"],
    [true, 3, 6, 8, "Search results", "4–6 of 8"],
    [true, 3, 3, 8, "Search results", "8 matches"],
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

  it("keeps the label and count inside the available width when ink metrics are unavailable", () => {
    const alignments: string[] = [];
    const c = {
      textAlign: "left",
      save: vi.fn(),
      restore: vi.fn(),
      beginPath: vi.fn(),
      fill: vi.fn(),
      fillText: vi.fn(function (this: { textAlign: string }, _text: string, _x: number, _y: number) {
        alignments.push(this.textAlign);
      }),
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
    expect(alignments).toEqual(["left", "left"]);
    const labelEnd = x + c.measureText(label).width;
    expect(c.arc.mock.calls[0]![0]).toBe((labelEnd + countX) / 2);
    expect(countX + c.measureText(count).width).toBeLessThanOrEqual(160);
    expect(c.restore).toHaveBeenCalledOnce();
  });
  it.each([
    {
      label: "Apps",
      detail: "22 total",
      titleBounds: [5, 6.5],
      countBounds: [5, 4],
    },
    {
      label: "Search results",
      detail: "1 match",
      titleBounds: [5.5, 4.4],
      countBounds: [5, 4],
    },
    {
      label: "Transactions",
      detail: "No matches",
      titleBounds: [6, 4],
      countBounds: [4, 5.5],
    },
  ])(
    "keeps $detail beside $label and aligns the ink dot with both text runs",
    ({ label, detail, titleBounds, countBounds }) => {
      const center = 120;
      const c = {
        save: vi.fn(),
        restore: vi.fn(),
        fill: vi.fn(),
        beginPath: vi.fn(),
        fillText: vi.fn(),
        arc: vi.fn(),
        measureText: (s: string) => {
          const [up, down] = s === label ? titleBounds : countBounds;
          return {
            width: s.length * 7,
            actualBoundingBoxAscent: up,
            actualBoundingBoxDescent: down,
          };
        },
      };
      drawCollectionHeading(
        c as unknown as CanvasRenderingContext2D,
        { label, detail, announcement: label },
        10,
        center,
        300,
        { fg: "ink", muted: "soft" },
      );
      const [[, x, labelY], [, countX, detailY]] = c.fillText.mock.calls;
      const target = center + (titleBounds[1]! - titleBounds[0]!) / 2;
      expect([x, labelY]).toEqual([10, center]);
      const labelEnd = x + c.measureText(label).width;
      expect(countX).toBe(labelEnd + 18);
      expect(c.arc.mock.calls[0]![0]).toBe((labelEnd + countX) / 2);
      expect(c.arc.mock.calls[0]![1]).toBeCloseTo(target);
      expect(detailY + (countBounds[1]! - countBounds[0]!) / 2).toBeCloseTo(
        target,
      );
    },
  );
  it("ellipsizes a narrow Settings label while keeping the measured total in the left cluster", () => {
    const heading = collectionHeading("Settings", false, 0, 4, 4);
    const c = {
      save: vi.fn(), restore: vi.fn(), fillText: vi.fn(), beginPath: vi.fn(), arc: vi.fn(), fill: vi.fn(),
      measureText: (s: string) => ({ width: s.length * 7 }),
    };
    drawCollectionHeading(c as unknown as CanvasRenderingContext2D, heading, 8, 50, 90,
      { fg: "ink", muted: "soft" });
    expect(c.fillText.mock.calls).toEqual([["Se…", 8, 50], ["4 total", 47, 50]]);
    expect(heading.announcement).toBe("Settings, 4 total");
  });

  it("gives the title the full width when the count cannot fit and keeps the count announcement", () => {
    const c = {
      save: vi.fn(), restore: vi.fn(), fillText: vi.fn(),
      measureText: (s: string) => ({ width: s.length * 7 }),
    };
    const heading = collectionHeading("Fields", false, 0, 1, 1);
    drawCollectionHeading(c as unknown as CanvasRenderingContext2D, heading, 8, 50, 64,
      { fg: "ink", muted: "soft" });
    expect(c.fillText.mock.calls).toEqual([["Fields", 8, 50]]);
    expect(heading.announcement).toBe("Fields, 1 total");
  });

  it("measures the actual ellipsized label for alignment", () => {
    const c = {
      save: vi.fn(),
      restore: vi.fn(),
      fill: vi.fn(),
      beginPath: vi.fn(),
      fillText: vi.fn(),
      arc: vi.fn(),
      measureText: (s: string) => ({
        width: s.length * 7,
        actualBoundingBoxAscent: 5,
        actualBoundingBoxDescent: s.endsWith("…") ? 3 : 7,
      }),
    };
    drawCollectionHeading(
      c as unknown as CanvasRenderingContext2D,
      collectionHeading("A very long grouping title", false, 0, 22, 22),
      10,
      120,
      140,
      { fg: "ink", muted: "soft" },
    );
    expect(c.fillText.mock.calls[0]![0]).toMatch(/…$/);
    expect(c.arc.mock.calls[0]![1]).toBe(119);
    expect(c.fillText.mock.calls[1]![2]).toBe(118);
  });
});
