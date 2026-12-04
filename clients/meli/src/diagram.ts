export interface DiagramBranch {
  label: string;
  count: number;
  sample: string;
  open: () => void;
}
export interface Diagram {
  origin: string;
  unit?: "operation";
  branches: DiagramBranch[];
}
export function branchCount(diagram: Diagram, branch: DiagramBranch) {
  return (
    branch.count +
    " " +
    (diagram.unit ?? "record") +
    (branch.count === 1 ? "" : "s")
  );
}
type Ink = {
  fg: string;
  muted: string;
  line: string;
  panel: string;
  accent: string;
};
type Geometry = {
  height: number;
  root: { x: number; y: number };
  branches: { x: number; y: number; w: number; h: number }[];
};
export function diagramGeometry(
  width: number,
  count: number,
  compact = false,
): Geometry {
  const narrow = width < 520,
    n = Math.max(1, count),
    pad = narrow ? 8 : 16;
  if (compact) {
    const left = Math.min(130, Math.floor(width * 0.3));
    return {
      height: count ? 44 + (count - 1) * 48 : 44,
      root: { x: left - 9, y: 22 },
      branches: Array.from({ length: count }, (_, i) => ({
        x: left + 5,
        y: i * 48,
        w: Math.max(1, width - left - 8),
        h: 44,
      })),
    };
  }
  if (narrow) {
    return {
      height: 72 + n * 50,
      root: { x: pad + 10, y: 22 },
      branches: Array.from({ length: count }, (_, i) => ({
        x: pad + 39,
        y: 50 + i * 50,
        w: width - pad * 2 - 39,
        h: 44,
      })),
    };
  }
  const columns = Math.min(n, width < 760 ? 3 : 4),
    lines = Math.ceil(n / columns),
    cell = (width - 2 * pad) / columns;
  return {
    height: 92 + lines * 68,
    root: { x: width / 2, y: 18 },
    branches: Array.from({ length: count }, (_, i) => ({
      x: pad + (i % columns) * cell + 6,
      y: 70 + Math.floor(i / columns) * 68,
      w: cell - 12,
      h: 52,
    })),
  };
}
export function drawDiagram(
  ctx: CanvasRenderingContext2D,
  diagram: Diagram,
  width: number,
  ink: Ink,
  onHit: (b: DiagramBranch, x: number, y: number, w: number, h: number) => void,
  compact = false,
) {
  const g = diagramGeometry(width, diagram.branches.length, compact),
    narrow = width < 520 || compact;
  const root = g.root;
  function text(
    s: string,
    x: number,
    y: number,
    w: number,
    px: number,
    weight: number,
    color: string,
    align: CanvasTextAlign = "left",
  ) {
    ctx.font = weight + " " + px + "px Inter, system-ui, sans-serif";
    ctx.textAlign = align;
    ctx.textBaseline = "middle";
    ctx.fillStyle = color;
    let value = s;
    if (ctx.measureText(value).width > w) {
      let l = 0,
        r = value.length;
      while (l < r) {
        const m = Math.ceil((l + r) / 2);
        if (ctx.measureText(value.slice(0, m) + "…").width <= w) l = m;
        else r = m - 1;
      }
      value = value.slice(0, l) + "…";
    }
    ctx.fillText(value, x, y);
  }
  ctx.save();
  ctx.lineWidth = 1;
  for (const r of g.branches) {
    ctx.strokeStyle = ink.line;
    ctx.beginPath();
    if (narrow) {
      ctx.moveTo(root.x, root.y + 7);
      ctx.lineTo(root.x, r.y + r.h / 2);
      ctx.lineTo(r.x + 1, r.y + r.h / 2);
    } else {
      const dest = r.x + r.w / 2;
      ctx.moveTo(root.x, root.y + 12);
      ctx.bezierCurveTo(root.x, r.y - 23, dest, root.y + 35, dest, r.y);
    }
    ctx.stroke();
  }
  for (const [i, branch] of diagram.branches.entries()) {
    const r = g.branches[i]!;
    ctx.fillStyle = ink.panel;
    ctx.strokeStyle = ink.line;
    ctx.beginPath();
    ctx.roundRect(r.x, r.y, r.w, r.h, 10);
    ctx.fill();
    ctx.stroke();
    text(branch.label, r.x + 11, r.y + r.h * 0.35, r.w - 23, 13, 600, ink.fg);
    text(
      branchCount(diagram, branch) +
        (branch.sample ? " · " + branch.sample : ""),
      r.x + 11,
      r.y + r.h * 0.73,
      r.w - 23,
      11,
      440,
      ink.muted,
    );
    onHit(branch, r.x, r.y, r.w, r.h);
  }
  if (narrow) {
    ctx.beginPath();
    ctx.arc(root.x, root.y, 4, 0, Math.PI * 2);
    ctx.fillStyle = ink.accent;
    ctx.fill();
    if (compact) text(diagram.origin, 0, root.y, root.x - 9, 12, 630, ink.fg);
    else text(diagram.origin, root.x + 15, root.y, width - 50, 14, 630, ink.fg);
  } else {
    text(diagram.origin, root.x, root.y, width - 60, 16, 610, ink.fg, "center");
  }
  ctx.restore();
  return g.height;
}
