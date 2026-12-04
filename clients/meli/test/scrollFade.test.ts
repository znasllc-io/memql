import { describe, expect, it, vi } from "vitest";
import { inlineScrollMask, paintScrollFade, scrollFadeEdges } from "../src/scrollFade";

describe("scroll edge fades", () => {
  const box = { x: 50, y: 80, w: 180, h: 120 };

  it("only fades the edge with actual content beyond the viewport", () => {
    expect(scrollFadeEdges(120, 0, 0)).toEqual({ top: 0, bottom: 0 });
    expect(scrollFadeEdges(120, 0, 76)).toEqual({ top: 0, bottom: 12 });
    expect(scrollFadeEdges(120, 76, -1)).toEqual({ top: 12, bottom: 0 });
    expect(scrollFadeEdges(120, 35, 41)).toEqual({ top: 12, bottom: 12 });
    expect(scrollFadeEdges(120, 2.5, 3)).toEqual({ top: 2.5, bottom: 3 });
  });

  it("leaves most of a tiny reading pane at full contrast", () => {
    expect(scrollFadeEdges(32, 15, 50)).toEqual({ top: 4, bottom: 4 });
    expect(scrollFadeEdges(0, 15, 50)).toEqual({ top: 0, bottom: 0 });
  });

  it("thins only the painted body edges and restores the context for controls", () => {
    const addColorStop = vi.fn();
    const context = {
      save: vi.fn(), restore: vi.fn(), fillRect: vi.fn(),
      createLinearGradient: vi.fn(() => ({ addColorStop })),
      globalCompositeOperation: "source-over",
    };
    const canvas = context as unknown as CanvasRenderingContext2D;
    paintScrollFade(canvas, box, { top: 0, bottom: 0 });
    expect(context.save).not.toHaveBeenCalled();
    paintScrollFade(canvas, box, { top: 4, bottom: 12 });
    expect(context.save).toHaveBeenCalledOnce();
    expect(context.globalCompositeOperation).toBe("destination-out");
    expect(context.fillRect.mock.calls).toEqual([[50, 80, 180, 4], [50, 188, 180, 12]]);
    expect(context.createLinearGradient.mock.calls).toEqual([[0, 80, 0, 84], [0, 200, 0, 188]]);
    expect(addColorStop).toHaveBeenCalledWith(0, "rgba(0, 0, 0, 0.8)");
    expect(addColorStop).toHaveBeenCalledWith(1, "transparent");
    expect(context.restore).toHaveBeenCalledOnce();
  });

  it("uses identical bounds for native content in a clipped receipt", () => {
    expect(inlineScrollMask({ top: 0, bottom: 0 })).toBe("none");
    const mask = inlineScrollMask({ top: 0, bottom: 5 });
    expect(mask).toContain("to bottom, black 0, black calc(100% - 5px)");
    expect(inlineScrollMask({ top: 3, bottom: 0 })).toContain("black 3px, black 100%");
  });
});
