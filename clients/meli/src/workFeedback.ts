import type { Action } from "./Canvas";

const hitSize = 44;
const paths: Record<string, string> = {
  like: "M12 20.5 3.9 12.6C.3 8.8 2.7 3.5 7.2 3.5c2.1 0 3.7 1.1 4.8 2.8 1.1-1.7 2.7-2.8 4.8-2.8 4.5 0 6.9 5.3 3.3 9.1Z",
  dislike:
    "M19 3.5h2.5v9H19z M16.5 12.5l-4.2 7.3c-.7 1.2-2.4.8-2.7-.4-.3-1.5.5-4.2 1-5.9H5.4c-1.6 0-2.5-1.2-2.1-2.7l1.3-5.1c.4-1.3 1.4-2.2 2.9-2.2h5.6l3.4 1.2Z",
  history: "M3 5v5h5 M3.3 10a9 9 0 1 1 1.1 6.4 M12 7v5l3 2",
  bookmark: "M6 3.5h12v17l-6-4-6 4Z",
  regenerate: "M20 9a8 8 0 1 0-.7 7 M20 3.7V9h-5.3",
};

export function feedbackButtons(
  actions: Action[],
  left: number,
  top: number,
  width: number,
  wrappedOffset = 0,
) {
  const { wrapped, perRow } = feedbackHeader(width, actions.length);
  const right = left + width;
  return actions.map((action, index) => {
    if (!wrapped || index === actions.length - 1) {
      return { action, x: right - (actions.length - index) * hitSize, y: top, w: hitSize, h: hitSize };
    }
    const row = Math.floor(index / perRow);
    const rowEnd = Math.min(actions.length - 1, (row + 1) * perRow);
    return { action, x: right - (rowEnd - index) * hitSize,
      y: top + wrappedOffset + (row + 1) * hitSize, w: hitSize, h: hitSize };
  });
}

// Keep the disclosure at the right edge of the caption. If the expanded
// actions cannot share that row with a readable caption, wrap the actions.
export function feedbackHeader(width: number, count: number) {
  const perRow = Math.max(1, Math.floor(width / hitSize));
  const wrapped = count > 1 && width - count * hitSize - 8 < 140;
  return {
    wrapped, perRow,
    captionWidth: Math.max(0, width - (count ? (wrapped ? 1 : count) * hitSize + 8 : 0)),
    height: count ? (1 + (wrapped ? Math.ceil((count - 1) / perRow) : 0)) * hitSize : 0,
  };
}

export function drawFeedbackGlyph(
  c: CanvasRenderingContext2D,
  glyph: string,
  x: number,
  y: number,
  color: string,
  pressed = false,
) {
  c.save();
  c.translate(x, y);
  if (glyph === "more") {
    c.fillStyle = color;
    for (const dx of [-5, 0, 5]) {
      c.beginPath();
      c.arc(dx, 0, 1.4, 0, 2 * Math.PI);
      c.fill();
    }
  } else if (paths[glyph]) {
    c.scale(0.78, 0.78);
    c.translate(-12, -12);
    c.strokeStyle = color;
    c.lineWidth = 1.7;
    c.lineCap = "round";
    c.lineJoin = "round";
    const path = new Path2D(paths[glyph]);
    if (pressed) {
      c.fillStyle = color;
      c.fill(path);
    }
    c.stroke(path);
  }
  c.restore();
}
