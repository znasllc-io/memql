import { CanvasRange } from "./CanvasRange";
import type { Plot } from "./hiveCamera";

export interface HiveDepth {
  stops: { label: string; value: string }[];
  active: number;
  select: (index: number) => void;
}

const inset = 20;
const clamp = (value: number, max: number) => Math.min(max, Math.max(0, value));

export function drawHiveDepth(
  c: CanvasRenderingContext2D,
  box: Plot,
  depth: HiveDepth,
  preview: number | null,
  focused: boolean,
  ink: {
    fg: string;
    muted: string;
    line: string;
    paper: string;
    accent: string;
  },
) {
  const { stops } = depth;
  if (stops.length < 2) return;
  const index = clamp(preview ?? depth.active, stops.length - 1);
  const left = box.x + inset,
    right = box.x + box.w - inset;
  const spacing = (right - left) / (stops.length - 1);
  const y = box.y + 14;
  const activeX = left + index * spacing;
  c.save();
  c.lineCap = "round";
  const line = (end: number, color: string, width: number) => {
    c.beginPath();
    c.moveTo(left, y);
    c.lineTo(end, y);
    c.strokeStyle = color;
    c.lineWidth = width;
    c.stroke();
  };
  line(right, ink.line, 1.5);
  line(activeX, ink.accent, 1.8);
  c.textBaseline = "middle";
  c.textAlign = "center";
  for (let i = 0; i < stops.length; i++) {
    const x = left + spacing * i;
    c.beginPath();
    c.arc(x, y, i === index ? 6 : 2.8, 0, Math.PI * 2);
    c.fillStyle = i <= index ? ink.accent : ink.muted;
    c.fill();
    if (i === index) {
      c.beginPath();
      c.arc(x, y, 2, 0, Math.PI * 2);
      c.fillStyle = ink.paper;
      c.fill();
      if (focused) {
        c.beginPath();
        c.arc(x, y, 9.5, 0, Math.PI * 2);
        c.lineWidth = 1.4;
        c.strokeStyle = ink.accent;
        c.stroke();
      }
    }
    if (preview === null) {
      c.font =
        (i === index ? "650" : "470") + " 11px Inter, system-ui, sans-serif";
      c.fillStyle = i === index ? ink.fg : ink.muted;
      c.fillText(stops[i]!.label, x, y + 18);
    }
  }
  if (preview !== null) {
    const label = stops[index]!.value;
    c.font = "560 12px Inter, system-ui, sans-serif";
    const half = Math.min(c.measureText(label).width, box.w) / 2;
    const x = Math.max(box.x + half, Math.min(box.x + box.w - half, activeX));
    c.fillStyle = ink.fg;
    c.fillText(label, x, y + 18, box.w);
  }
  c.restore();
}

/** The range supplies keyboard and assistive input to the WebGL-drawn track. */
export function HiveDepthControl({
  box,
  depth,
  preview,
  setPreview,
  setFocus,
}: {
  box: Plot;
  depth: HiveDepth;
  preview: number | null;
  setPreview: (index: number | null) => void;
  setFocus: (visible: boolean) => void;
}) {
  return (
    <CanvasRange
      box={box}
      label="Hive depth"
      active={depth.active}
      max={depth.stops.length - 1}
      inset={inset}
      preview={preview}
      setPreview={setPreview}
      setFocus={setFocus}
      onSelect={depth.select}
      valueText={(i) => depth.stops[i]!.label + " · " + depth.stops[i]!.value}
    />
  );
}
