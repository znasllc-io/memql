import type { Action } from "./Canvas";

export interface WorkControls {
  actions: Action[];
  label?: string;
}

const font = "560 13px Inter, system-ui, sans-serif";
const targetHeight = 44;
const detailGap = 18;
const topInset = 3, bottomInset = 6;
export const workControlRowHeight = topInset + targetHeight + bottomInset;
export const isPagingGlyph = (
  glyph: Action["glyph"],
): glyph is "previous" | "next" => glyph === "previous" || glyph === "next";

export function layoutWorkControls(
  c: CanvasRenderingContext2D,
  controls: WorkControls,
  width: number,
  compact = false,
) {
  c.save();
  c.font = font;
  const gap = compact ? 4 : 8;
  const groupGap = compact ? 16 : 25;
  const widths = controls.actions.map((action) =>
    isPagingGlyph(action.glyph)
      ? Math.min(width, targetHeight)
      : Math.min(
          width,
          Math.max(
            compact ? 44 : 56,
            Math.ceil(c.measureText(action.label).width +
              (action.detailLabel ? detailGap + c.measureText(action.detailLabel).width : 0)) + (compact ? 15 : 30),
          ),
        ),
  );
  c.restore();
  let commitStart = widths.length;
  while (commitStart && controls.actions[commitStart - 1]!.emphasis)
    commitStart--;
  const commitWidth =
    widths.slice(commitStart).reduce((total, w) => total + w, 0) +
    Math.max(0, widths.length - commitStart - 1) * gap;
  const buttons = [];
  let divider: { x: number; y: number } | undefined;
  let x = 0,
    y = topInset;
  for (let i = 0; i < widths.length; i++) {
    const action = controls.actions[i]!,
      w = widths[i]!;
    const separates = i === commitStart && i > 0;
    const required = separates ? commitWidth : w;
    let space = x ? (separates ? groupGap : gap) : 0;
    if (x && x + space + required > width) {
      x = 0;
      y += targetHeight + 2;
      // Carry the dot with the pair when wrapping. On very narrow surfaces
      // give the commit buttons the full line.
      space = separates && groupGap + required <= width ? groupGap : 0;
    }
    if (separates && space)
      divider = { x: x + space / 2, y: y + targetHeight / 2 };
    x += space;
    buttons.push({ action, x, y, w, h: targetHeight });
    x += w;
  }
  return {
    buttons,
    divider,
    height: buttons.length ? y + targetHeight + bottomInset : 0,
  };
}

export type WorkControlsLayout = ReturnType<typeof layoutWorkControls>;

export function drawPagingArrow(
  c: CanvasRenderingContext2D,
  direction: "previous" | "next",
  centerX: number,
  centerY: number,
  color: string,
) {
  const sign = direction === "previous" ? -1 : 1;
  c.save();
  c.beginPath();
  c.strokeStyle = color;
  c.lineWidth = 1.6;
  c.lineCap = "round";
  c.lineJoin = "round";
  const tip = centerX + 7 * sign;
  c.moveTo(centerX - 7 * sign, centerY);
  c.lineTo(tip, centerY);
  c.moveTo(centerX + 2 * sign, centerY - 5);
  c.lineTo(tip, centerY);
  c.lineTo(centerX + 2 * sign, centerY + 5);
  c.stroke();
  c.restore();
}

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
    blue: string;
    tint: string;
  },
) {
  c.save();
  c.textAlign = "center";
  c.textBaseline = "middle";
  c.font = font;
  const dot = (x: number, y: number) => {
    c.beginPath();
    c.arc(x, y, 2, 0, Math.PI * 2);
    c.fillStyle = ink.muted;
    c.fill();
  };
  if (layout.divider) {
    const { x, y } = layout.divider;
    if (top + y >= viewportTop && top + y < viewportBottom) {
      dot(left + x, top + y);
    }
  }
  for (const { action, x, y, w, h } of layout.buttons) {
    const at = top + y;
    if (at + h <= viewportTop || at >= viewportBottom) continue;
    const primary = action.emphasis === "primary";
    c.beginPath();
    c.roundRect(left + x + 0.5, at + 5.5, w - 1, h - 11, 16);
    c.fillStyle = primary ? ink.tint : ink.panel;
    c.fill();
    c.strokeStyle = ink.line;
    c.lineWidth = 1;
    c.stroke();
    const color = action.disabled ? ink.muted : primary ? ink.blue : ink.fg;
    const cx = left + x + w / 2,
      cy = at + h / 2;
    if (isPagingGlyph(action.glyph)) {
      drawPagingArrow(c, action.glyph, cx, cy, color);
    } else if (action.detailLabel) {
      const labelWidth = c.measureText(action.label).width;
      const detailWidth = c.measureText(action.detailLabel).width;
      const scale = Math.min(1, (w - 12) / Math.max(1, labelWidth + detailGap + detailWidth));
      const edge = cx - (labelWidth + detailGap + detailWidth) * scale / 2;
      c.fillStyle = color;
      c.fillText(action.label, edge + labelWidth * scale / 2, cy, labelWidth * scale);
      dot(edge + (labelWidth + detailGap / 2) * scale, cy);
      c.fillStyle = ink.muted;
      c.fillText(action.detailLabel, edge + (labelWidth + detailGap + detailWidth / 2) * scale, cy, detailWidth * scale);
    } else {
      c.fillStyle = color;
      c.fillText(action.label, cx, cy, w - 16);
    }
  }
  c.restore();
}
