import type { Plot } from "./hiveCamera";

export function scrollFadeEdges(height: number, hiddenAbove: number, hiddenBelow: number) {
  const limit = Math.max(0, Math.min(12, height / 8));
  return {
    top: Math.max(0, Math.min(limit, hiddenAbove)),
    bottom: Math.max(0, Math.min(limit, hiddenBelow)),
  };
}

type FadeEdges = ReturnType<typeof scrollFadeEdges>;
const edgeOpacity = 0.8;

export function paintScrollFade(c: CanvasRenderingContext2D, box: Plot, edges: FadeEdges) {
  if ((!edges.top && !edges.bottom) || box.w <= 0) return;
  c.save();
  // Thin the painted content itself so the live background shows through in either theme.
  c.globalCompositeOperation = "destination-out";
  const band = (edge: number, inside: number) => {
    const gradient = c.createLinearGradient(0, edge, 0, inside);
    gradient.addColorStop(0, `rgba(0, 0, 0, ${edgeOpacity})`);
    gradient.addColorStop(1, "transparent");
    c.fillStyle = gradient;
    c.fillRect(box.x, Math.min(edge, inside), box.w, Math.abs(edge - inside));
  };
  if (edges.top) band(box.y, box.y + edges.top);
  if (edges.bottom) band(box.y + box.h, box.y + box.h - edges.bottom);
  c.restore();
}

// Some receipts also contain native HTML inside the same clipping rectangle.
export function inlineScrollMask({top, bottom}: FadeEdges) {
  if (!top && !bottom) return "none";
  const edge = `rgba(0, 0, 0, ${1 - edgeOpacity})`;
  const start = top ? `${edge} 0, black ${top}px` : "black 0";
  const end = bottom ? `black calc(100% - ${bottom}px), ${edge} 100%` : "black 100%";
  return `linear-gradient(to bottom, ${start}, ${end})`;
}
