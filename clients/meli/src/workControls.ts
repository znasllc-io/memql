import type { Action } from "./Canvas";

export interface WorkControls {
  actions: Action[];
  label?: string;
}

const font = "560 13px Inter, system-ui, sans-serif";
const targetHeight = 44;

export function layoutWorkControls(
  c: CanvasRenderingContext2D,
  controls: WorkControls,
  width: number,
  compact = false,
) {
  c.save();
  c.font = font;
  const buttons = [];
  let x = 0,
    y = 3;
  for (const action of controls.actions) {
    const w = Math.min(
      width,
      Math.max(
        compact ? 44 : 56,
        Math.ceil(c.measureText(action.label).width) + (compact ? 15 : 30),
      ),
    );
    if (x && x + w > width) {
      x = 0;
      y += targetHeight + 2;
    }
    buttons.push({ action, x, y, w, h: targetHeight });
    x += w + (compact ? 4 : 8);
  }
  c.restore();
  return { buttons, height: buttons.length ? y + targetHeight + 6 : 0 };
}

export type WorkControlsLayout = ReturnType<typeof layoutWorkControls>;

export function drawWorkControls(
  c: CanvasRenderingContext2D,
  layout: WorkControlsLayout,
  left: number,
  top: number,
  viewportTop: number,
  viewportBottom: number,
  ink: {
    fg: string;
    muted: string;
    panel: string;
    line: string;
    accent: string;
    onAccent: string;
  },
) {
  c.save();
  c.textAlign = "center";
  c.textBaseline = "middle";
  c.font = font;
  for (const { action, x, y, w, h } of layout.buttons) {
    const at = top + y;
    if (at + h <= viewportTop || at >= viewportBottom) continue;
    const primary = action.emphasis === "primary" && !action.disabled;
    c.beginPath();
    c.roundRect(left + x + 0.5, at + 5.5, w - 1, h - 11, 16);
    c.fillStyle = primary ? ink.accent : ink.panel;
    c.fill();
    c.strokeStyle = primary ? ink.accent : ink.line;
    c.lineWidth = 1;
    c.stroke();
    c.fillStyle = action.disabled ? ink.muted : primary ? ink.onAccent : ink.fg;
    c.fillText(action.label, left + x + w / 2, at + h / 2, w - 16);
  }
  c.restore();
}
