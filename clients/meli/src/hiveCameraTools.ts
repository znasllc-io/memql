import type { Plot } from "./hiveCamera";

const tools = [
  { id: "out", label: "Zoom 3D model out", path: "M4 12h16" },
  { id: "in", label: "Zoom 3D model in", path: "M4 12h16M12 4v16" },
  {
    id: "pan",
    label: "Switch to pan",
    path: "M3 12h18M12 3v18M3 12l3-3m-3 3 3 3m15-3-3-3m3 3-3 3M12 3l-3 3m3-3 3 3m-3 15-3-3m3 3 3-3",
  },
  {
    id: "fit",
    label: "Fit Hive to view",
    path: "M3 9V3h6M15 3h6v6M21 15v6h-6M9 21H3v-6",
  },
] as const;

export function cameraToolbar(plot: Plot, pan: boolean) {
  const margin = 4,
    size = 44;
  const columns = plot.w >= 4 * size + 2 * margin ? 4 : 2;
  const w = columns * size,
    h = (tools.length / columns) * size;
  if (plot.w < w + 2 * margin || plot.h < h + 2 * margin) return null;
  const x = plot.x + plot.w - margin - w,
    y = plot.y + margin;
  return {
    x,
    y,
    w,
    h,
    buttons: tools.map((tool, i) => ({
      ...tool,
      label: tool.id === "pan" && pan ? "Switch to orbit" : tool.label,
      path:
        tool.id === "pan" && pan
          ? "M3 15C-1 8 17 1 21 8s-13 17-18 7ZM9 12a3 3 0 1 0 6 0a3 3 0 1 0-6 0"
          : tool.path,
      x: x + (i % columns) * size,
      y: y + Math.floor(i / columns) * size,
      w: size,
      h: size,
    })),
  };
}

export function drawCameraToolbar(
  c: CanvasRenderingContext2D,
  plot: Plot,
  pan: boolean,
  focused: string,
  ink: { fg: string; panel: string; line: string },
) {
  const bar = cameraToolbar(plot, pan);
  if (!bar) return;
  c.save();
  c.beginPath();
  c.roundRect(bar.x + 1, bar.y + 1, bar.w - 2, bar.h - 2, 18);
  c.fillStyle = ink.panel;
  c.fill();
  c.strokeStyle = ink.line;
  c.lineWidth = 1;
  c.stroke();
  c.lineCap = "round";
  c.lineJoin = "round";
  for (const button of bar.buttons) {
    const cx = button.x + button.w / 2,
      cy = button.y + button.h / 2;
    c.strokeStyle = ink.fg;
    if (focused === button.id) {
      c.beginPath();
      c.arc(cx, cy, 16, 0, 2 * Math.PI);
      c.stroke();
    }
    c.save();
    c.translate(cx - 9, cy - 9);
    c.scale(0.75, 0.75);
    c.lineWidth = 1.8;
    c.stroke(new Path2D(button.path));
    c.restore();
  }
  c.restore();
}
