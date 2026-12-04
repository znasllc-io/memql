import type { Action } from "./Canvas";

// Reserve the expanded footer footprint even while only its disclosure is shown.
export const feedbackHeight = 52;
const hitSize = 44;
const paths: Record<string, string> = {
  like: "M12 20.5 3.9 12.6C.3 8.8 2.7 3.5 7.2 3.5c2.1 0 3.7 1.1 4.8 2.8 1.1-1.7 2.7-2.8 4.8-2.8 4.5 0 6.9 5.3 3.3 9.1Z",
  dislike:
    "M19 3.5h2.5v9H19z M16.5 12.5l-4.2 7.3c-.7 1.2-2.4.8-2.7-.4-.3-1.5.5-4.2 1-5.9H5.4c-1.6 0-2.5-1.2-2.1-2.7l1.3-5.1c.4-1.3 1.4-2.2 2.9-2.2h5.6l3.4 1.2Z",
  star: "M12 2.7l2.9 5.9 6.5.95-4.7 4.57 1.1 6.47L12 17.55l-5.8 3.04 1.1-6.47-4.7-4.57 6.5-.95Z",
  regenerate: "M20 9a8 8 0 1 0-.7 7 M20 3.7V9h-5.3",
};

export function feedbackButtons(
  actions: Action[],
  left: number,
  top: number,
  width: number,
) {
  const w = Math.min(hitSize, width / actions.length);
  return actions.map((action, i) => ({
    action,
    x: left + width - (actions.length - i) * w,
    y: top + 2,
    w,
    h: hitSize,
  }));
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
