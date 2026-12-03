import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
} from "react";
import { graphics, type Terrain } from "./graphics.js";
import {
  layoutHive,
  projectHive,
  pickHive,
  type ProjectedCell,
} from "./hiveGeometry.js";
import { fitHive, hiveAngle } from "./hiveViewport";
import { drawDiagram, diagramGeometry, type Diagram } from "./diagram";
import { drawProductMark, productName } from "./identity";
export interface Action {
  label: string;
  invoke: () => void;
  glyph?: string;
  disabled?: boolean;
}
export interface Entry extends Partial<Terrain> {
  title: string;
  detail?: string;
  action?: () => void;
  kind?: "utterance" | "answer" | "section";
  diagram?: Diagram;
  gapBefore?: number;
  compact?: boolean;
  weight?: number;
}
export interface CanvasView {
  key: string;
  heading: string;
  activity?: number;
  subtitle?: string;
  trail?: string;
  entries?: Entry[];
  hive?: boolean;
  actions?: Action[];
  menu?: Action[];
  back?: Action;
  message?: string;
  ask?: (text: string) => void;
  command?: {
    label: string;
    id: number;
    busy: boolean;
    submit: (note: string) => void;
    cancel: () => void;
  };
  draftHint?: string;
  locked?: boolean;
  badge?: number;
  viewNotifications?: () => void;
  context?: string;
  voice?: Action;
}
type Rect = { x: number; y: number; w: number; h: number };
type Hit = Action & Rect;
const rectStyle = (r: Rect): CSSProperties => ({
  left: r.x,
  top: r.y,
  width: r.w,
  height: r.h,
});
function useSize() {
  const [size, set] = useState(() => ({
    w: innerWidth,
    h: innerHeight,
    dpr: devicePixelRatio,
  }));
  useLayoutEffect(() => {
    const resize = () =>
      set({
        w: innerWidth,
        h: window.visualViewport?.height ?? innerHeight,
        dpr: devicePixelRatio,
      });
    resize();
    window.addEventListener("resize", resize);
    visualViewport?.addEventListener("resize", resize);
    return () => {
      window.removeEventListener("resize", resize);
      visualViewport?.removeEventListener("resize", resize);
    };
  }, []);
  return size;
}
function wrapped(
  ctx: CanvasRenderingContext2D,
  value: string,
  width: number,
): string[] {
  const result: string[] = [];
  for (const paragraph of value.split(/\r?\n/)) {
    let line = "";
    for (const word of paragraph.split(/\s+/)) {
      const next = line ? line + " " + word : word;
      if (line && ctx.measureText(next).width > width) {
        result.push(line);
        line = "";
      }
      for (const c of word) {
        if (line && ctx.measureText(line + c).width > width) {
          result.push(line);
          line = "";
        }
        line += c;
      }
      line += " ";
    }
    result.push(line.trimEnd());
  }
  return result;
}
const symbols: Record<string, string> = {
  back: "M15 5l-7 7 7 7",
  theme: "M20 15a8 8 0 0 1-11-11 8.5 8.5 0 1 0 11 11Z",
  bell: "M4 17l2-3v-4a6 6 0 0 1 12 0v4l2 3ZM10 20h4",
  send: "M12 20V4M5 11l7-7 7 7",
  next: "M9 5l7 7-7 7",
  menu: "M4 7h16M4 12h11M4 17h7",
  mic: "M9 6a3 3 0 0 1 6 0v6a3 3 0 0 1-6 0ZM5 11a7 7 0 0 0 14 0M12 18v4",
};
export function Canvas({ view }: { view: CanvasView }) {
  const canvas = useRef<HTMLCanvasElement>(null),
    engine = useRef<ReturnType<typeof graphics> | null>(null),
    texture = useRef<HTMLCanvasElement | null>(null),
    input = useRef<HTMLInputElement>(null);
  const { w, h, dpr } = useSize();
  const small = w < 720,
    margin = small ? 19 : Math.max(45, Math.min(90, w * 0.07));
  const [gpu, setGpu] = useState(0),
    [failure, setFailure] = useState(""),
    [controls, showControls] = useState<Hit[]>([]);
  const [night, setNight] = useState(() => {
    try {
      return (
        (localStorage.getItem("contour.appearance") ??
          (matchMedia("(prefers-color-scheme: dark)").matches
            ? "dark"
            : "light")) === "dark"
      );
    } catch {
      return false;
    }
  });
  const [draft, write] = useState(""),
    [scroll, setScroll] = useState(0),
    [offset, setOffset] = useState(0),
    [menu, setMenu] = useState(false),
    [focused, focus] = useState("");
  const terrain = useMemo(
    () =>
      view.hive
        ? (view.entries ?? []).map((e) => ({
            key: e.key,
            members: e.members,
            weight: e.weight ?? 1,
            status: e.status ?? -1,
          }))
        : [],
    [view.hive, view.entries],
  );
  const comb = useMemo(() => layoutHive(terrain), [terrain]);
  const projected = useRef<ProjectedCell[]>([]);
  const scrollHive = useRef<((delta: number) => void) | null>(null);
  const lastPageTurn = useRef(0);
  function showHiveRow(index: number) {
    if (history.state?.canvas)
      history.replaceState({ ...history.state, memqlHiveRow: index }, "");
    setOffset(index);
  }
  const [annotation, setAnnotation] = useState("");
  const command = view.command,
    hasComposer = !!(view.ask || command);
  useLayoutEffect(() => {
    setAnnotation("");
    if (command) input.current?.focus({ preventScroll: true });
  }, [command?.id]);
  const maxScroll = useRef(0),
    touch = useRef(0),
    wheel = useRef(0),
    drag = useRef(false);
  useLayoutEffect(() => {
    const node = canvas.current!;
    function init() {
      try {
        engine.current = graphics(node);
        texture.current = document.createElement("canvas");
        setFailure("");
        setGpu((n) => n + 1);
      } catch (e) {
        setFailure(String(e));
      }
    }
    init();
    const lost = (e: Event) => {
      e.preventDefault();
      setFailure("The graphics device disconnected. Restoring the canvas…");
    };
    node.addEventListener("webglcontextlost", lost);
    node.addEventListener("webglcontextrestored", init);
    return () => {
      engine.current?.dispose();
      node.removeEventListener("webglcontextlost", lost);
      node.removeEventListener("webglcontextrestored", init);
    };
  }, []);
  useLayoutEffect(() => {
    setScroll(0);
    setOffset(view.hive ? (history.state?.memqlHiveRow ?? 0) : 0);
    setMenu(false);
  }, [view.key]);
  const boxW = Math.min(w - margin * 2, 620),
    boxX = (w - boxW) / 2,
    boxY = h - 62;
  const chipW = command
    ? Math.min(boxW * 0.42, Math.max(63, command.label.length * 8 + 23))
    : 0;
  const askRect = {
    x: command ? boxX + chipW + 18 : boxX + 50,
    y: boxY + 2,
    w: command
      ? Math.max(0, boxW - chipW - 69)
      : boxW - (view.voice ? 145 : 105),
    h: 40,
  };
  const send = () => {
    if (command) {
      if (!command.busy) command.submit(annotation.trim());
      return;
    }
    if (!draft.trim() || view.locked || !view.ask) return;
    view.ask(draft.trim());
    write("");
  };
  useLayoutEffect(() => {
    if (!engine.current || !texture.current || !canvas.current) return;
    const buffer = texture.current,
      density = Math.min(2, dpr, Math.sqrt(4e6 / (w * h)));
    canvas.current.width = Math.round(w * density);
    canvas.current.height = Math.round(h * density);
    buffer.width = canvas.current.width;
    buffer.height = canvas.current.height;
    const c = buffer.getContext("2d")!;
    c.scale(density, density);
    const fg = night ? "#f1ede7" : "#272322",
      muted = night ? "#bcb7b0" : "#615d57",
      line = night ? "#4a443f" : "#cec7bc",
      panel = night ? "#201e20" : "#f7f4ec",
      amber = night ? "#f6a58c" : "#a63f28",
      blue = night ? "#b4b9e0" : "#535782",
      accent =
        view.context === "amber"
          ? amber
          : view.context === "blue"
            ? blue
            : view.context === "fern"
              ? night
                ? "#add2bc"
                : "#435e4d"
              : fg;
    const hits: Hit[] = [];
    const font = (px: number, weight = 430) => {
      c.font = `${weight} ${px}px Inter, system-ui, sans-serif`;
    };
    function text(
      s: string,
      x: number,
      y: number,
      size = 15,
      col = fg,
      weight = 430,
      maxW = Infinity,
    ) {
      font(size, weight);
      c.textBaseline = "middle";
      c.fillStyle = col;
      let display = s.replace(/\s+/g, " ").trim();
      if (c.measureText(display).width > maxW) {
        let l = 0,
          r = display.length;
        while (l < r) {
          const m = Math.ceil((l + r) / 2);
          if (c.measureText(display.slice(0, m) + "…").width <= maxW) l = m;
          else r = m - 1;
        }
        display = display.slice(0, l) + "…";
      }
      c.fillText(display, x, y);
    }
    function pill(
      x: number,
      y: number,
      bw: number,
      bh: number,
      fill: string,
      outline?: string,
    ) {
      c.beginPath();
      c.roundRect(x, y, bw, bh, Math.min(bh / 2, 20));
      c.fillStyle = fill;
      c.fill();
      if (outline) {
        c.strokeStyle = outline;
        c.lineWidth = 1;
        c.stroke();
      }
    }
    function rule(x: number, y: number, end: number) {
      c.strokeStyle = line;
      c.beginPath();
      c.moveTo(x, y);
      c.lineTo(end, y);
      c.stroke();
    }
    function hit(a: Action, x: number, y: number, bw: number, bh: number) {
      hits.push({ ...a, x, y, w: bw, h: bh });
      if (focused === a.label) {
        c.strokeStyle = accent;
        c.lineWidth = 2;
        c.strokeRect(x + 1, y + 1, bw - 2, bh - 2);
      }
    }
    function icon(a: Action, x: number, y: number, bw = 40) {
      const s = symbols[a.glyph ?? ""];
      if (s) {
        c.save();
        c.translate(x + (bw - 20) / 2, y + 10);
        c.scale(0.85, 0.85);
        c.strokeStyle = a.disabled ? line : fg;
        c.lineWidth = 1.6;
        c.lineCap = "round";
        c.lineJoin = "round";
        c.stroke(new Path2D(s));
        c.restore();
      } else text(a.glyph || a.label, x + 6, y + 20, 16);
      hit(a, x, y, bw, 40);
    }
    const productMark = { x: small ? 15 : 32, y: 16, size: 30 };
    drawProductMark(c, productMark.x, productMark.y, productMark.size, accent);
    text(productName, small ? 54 : 72, 31, 21, fg, 660);
    const hrx = w - (view.viewNotifications ? 96 : 54);
    icon(
      {
        label: night ? "Light appearance" : "Dark appearance",
        glyph: "theme",
        invoke: () => {
          setNight(!night);
          try {
            localStorage.setItem(
              "contour.appearance",
              night ? "light" : "dark",
            );
          } catch {}
        },
      },
      hrx,
      11,
    );
    if (view.viewNotifications) {
      icon(
        {
          label: "Notifications",
          glyph: "bell",
          invoke: view.viewNotifications,
        },
        w - 54,
        11,
      );
      if (view.badge) {
        pill(w - 23, 15, 7, 7, accent);
      }
    }
    const short = !!view.hive && h < 620;
    const trailY = short ? 57 : small ? 76 : 89;
    if (view.back)
      icon({ ...view.back, glyph: "back" }, margin - 9, trailY - 20, 34);
    text(
      view.trail || "Workspace",
      margin + (view.back ? 29 : 0),
      trailY,
      12,
      muted,
      480,
      w - margin * 2 - 35,
    );
    text(
      view.heading,
      margin,
      trailY + (short ? 27 : small ? 42 : 53),
      short ? 24 : small ? 31 : 46,
      fg,
      530,
      w - margin * 2,
    );
    if (view.subtitle)
      text(
        view.subtitle,
        margin,
        trailY + (short ? 51 : small ? 75 : 96),
        small ? 13 : 15,
        muted,
        450,
        w - margin * 2,
      );
    let top =
      trailY +
      (short
        ? view.subtitle
          ? 66
          : 44
        : view.subtitle
          ? small
            ? 99
            : 123
          : small
            ? 77
            : 98);
    const actions = view.actions ?? [];
    if (actions.length) {
      let x = margin;
      let y = top;
      for (const a of actions) {
        font(12, 520);
        const bw = Math.min(
          w - 2 * margin,
          Math.ceil(c.measureText(a.label).width) + 26,
        );
        if (x + bw > w - margin) {
          x = margin;
          y += 37;
        }
        pill(x, y, bw, 30, panel, line);
        text(
          a.label,
          x + 13,
          y + 15,
          12,
          a.disabled ? muted : accent,
          520,
          bw - 24,
        );
        hit(a, x, y, bw, 32);
        x += bw + 7;
      }
      top = y + 43;
    }
    const bottom = h - (hasComposer ? 91 : 44) - (view.message ? 23 : 0);
    const entries = view.entries ?? [];
    const hasHive = !!view.hive && comb.cells.length > 0;
    let camera = { centerX: w / 2, centerY: (top + bottom) / 2, scale: 1 };
    projected.current = [];
    scrollHive.current = null;
    if (hasHive) {
      const fullWidth = Math.min(w - margin * 2, 1050),
        origin = (w - fullWidth) / 2;
      // In landscape the keyboard and fixed chrome can leave only one row of
      // height. Give the mesh and the row list their own columns in that case.
      const landscape = h < 540 && w >= 530 && w > h * 1.25;
      const graphicWidth = landscape ? fullWidth * 0.42 : fullWidth;
      const left = landscape ? origin + graphicWidth + 18 : origin,
        column = landscape ? fullWidth - graphicWidth - 18 : fullWidth;
      const available = Math.max(0, bottom - top),
        rowHeight = short ? 44 : small ? 52 : 56;
      const pageFooter = entries.length > 1 ? 38 : 0;
      const graphicHeight = landscape
        ? Math.max(0, available - 22)
        : Math.max(
            0,
            Math.min(
              short ? 150 : 310,
              available * 0.44,
              available - rowHeight - pageFooter - 25,
            ),
          );
      const listTop = landscape
        ? top
        : top + graphicHeight + (graphicHeight > 50 ? 24 : 6);
      const capacity = Math.max(1, Math.floor((bottom - listTop) / rowHeight));
      const paged = entries.length > capacity;
      const perPage = paged
        ? Math.max(1, Math.floor((bottom - listTop - 38) / rowHeight))
        : capacity;
      const from = Math.min(
        Math.floor(offset / perPage) * perPage,
        Math.floor((entries.length - 1) / perPage) * perPage,
      );
      const to = Math.min(from + perPage, entries.length);
      const changePage = (delta: number) => {
        const next = Math.max(
          0,
          Math.min(
            Math.floor((entries.length - 1) / perPage) * perPage,
            from + Math.sign(delta) * perPage,
          ),
        );
        if (next !== from) showHiveRow(next);
      };
      if (paged) scrollHive.current = changePage;
      if (graphicHeight > 5) {
        camera = fitHive(
          comb,
          origin + graphicWidth * 0.06,
          top + 7,
          graphicWidth * 0.88,
          Math.max(1, graphicHeight - 16),
        );
        projected.current = projectHive(comb, camera, hiveAngle).cells;
      }
      if (graphicHeight > 50) {
        const labels = [
          ["Complete", muted],
          ["Active", blue],
          ["Needs attention", amber],
        ];
        let x = origin;
        for (const [label, color] of labels) {
          text(label!, x, top + graphicHeight + 8, 11, color!, 510);
          font(11, 510);
          x += c.measureText(label!).width + 20;
        }
      }
      for (let i = from; i < to; i++) {
        const e = entries[i]!,
          y = listTop + (i - from) * rowHeight,
          ink = e.status === 2 ? amber : e.status === 1 ? blue : muted;
        rule(left, y, left + column);
        c.strokeStyle = ink;
        c.fillStyle = ink;
        c.lineWidth = 1.5;
        c.beginPath();
        if (e.status === 2) {
          c.moveTo(left + 6, y + 11);
          c.lineTo(left + 11, y + 16);
          c.lineTo(left + 6, y + 21);
          c.lineTo(left + 1, y + 16);
          c.closePath();
          c.stroke();
        } else {
          c.arc(left + 6, y + 16, 3.5, e.status === 1 ? 0.6 : 0, Math.PI * 2);
          if (e.status === 0) c.fill();
          else c.stroke();
        }
        text(e.title, left + 22, y + 16, small ? 14 : 16, fg, 540, column - 50);
        if (e.detail)
          text(
            e.detail,
            left + 22,
            y + rowHeight - 13,
            small ? 11 : 12,
            muted,
            450,
            column - 50,
          );
        if (e.action) {
          text("›", left + column - 14, y + rowHeight / 2, 18, muted);
          hit(
            { label: e.title + " · " + (e.detail || "Open"), invoke: e.action },
            left,
            y,
            column,
            rowHeight,
          );
        }
      }
      if (paged) {
        const y = Math.min(bottom - 38, listTop + (to - from) * rowHeight);
        text(
          from + 1 + "–" + to + " of " + entries.length,
          left + 2,
          y + 19,
          12,
          muted,
          490,
        );
        icon(
          {
            label: "Previous work items",
            glyph: "back",
            disabled: from === 0,
            invoke: () => changePage(-1),
          },
          left + column - 88,
          y,
          42,
        );
        icon(
          {
            label: "Next work items",
            glyph: "next",
            disabled: to === entries.length,
            invoke: () => changePage(1),
          },
          left + column - 42,
          y,
          42,
        );
      }
      maxScroll.current = 0;
    } else {
      const column = Math.min(w - 2 * margin, 950);
      let yy = top - scroll;
      c.save();
      c.beginPath();
      c.rect(margin, top, column, Math.max(0, bottom - top));
      c.clip();
      for (const [i, e] of entries.entries()) {
        yy += e.gapBefore ?? 0;
        if (e.diagram) {
          const diagram = e.diagram,
            height = diagramGeometry(column, diagram.branches.length).height;
          if (yy + height > top && yy < bottom) {
            const targets: {
              label: string;
              invoke: () => void;
              x: number;
              y: number;
              w: number;
              h: number;
            }[] = [];
            c.save();
            c.translate(margin, yy);
            drawDiagram(
              c,
              diagram,
              column,
              { fg, muted, line, panel, accent },
              (b, x, y, bw, bh) => {
                targets.push({
                  label: b.label + " · " + b.count + " related records",
                  invoke: b.open,
                  x: x + margin,
                  y: y + yy,
                  w: bw,
                  h: bh,
                });
              },
            );
            c.restore();
            for (const t of targets) {
              const start = Math.max(t.y, top),
                end = Math.min(t.y + t.h, bottom);
              if (end > start) hit(t, t.x, start, t.w, end - start);
            }
          }
          yy += height;
          continue;
        }
        const isText = e.kind === "answer" || e.kind === "utterance",
          section = e.kind === "section",
          size = section ? 12 : small ? 15 : 17;
        font(size, section ? 610 : 480);
        const lines = wrapped(c, e.title, column - (e.action ? 35 : 14));
        font(13);
        const sub = e.detail ? wrapped(c, e.detail, column - 28) : [];
        const height = Math.max(
          section ? 35 : e.compact ? 44 : 52,
          lines.length * (size + 6) +
            sub.length * 19 +
            (e.compact ? 7 : isText ? 22 : 18),
        );
        if (yy + height > top && yy < bottom) {
          let ty = yy + 14;
          for (const s of lines) {
            text(
              s,
              margin + 4,
              ty,
              size,
              section ? accent : fg,
              section ? 630 : 480,
            );
            ty += size + 6;
          }
          for (const s of sub) {
            text(
              s,
              margin + 4,
              ty,
              13,
              e.status === 2 ? amber : e.status === 1 ? blue : muted,
            );
            ty += 19;
          }
          if (e.action) {
            text("›", margin + column - 14, yy + 19, 18, accent);
            const start = Math.max(yy, top),
              end = Math.min(yy + height, bottom);
            if (end > start)
              hit(
                { label: e.title + " · " + (i + 1), invoke: e.action },
                margin,
                start,
                column,
                end - start,
              );
          }
          if (!section) rule(margin, yy + height - 2, margin + column);
        }
        yy += height;
      }
      c.restore();
      maxScroll.current = Math.max(0, yy + scroll - bottom);
      if (scroll > maxScroll.current) setScroll(maxScroll.current);
      if (maxScroll.current > 0) {
        const n = scroll / maxScroll.current;
        const len = Math.min(42, Math.max(12, (bottom - top) / 4)),
          pos = top + n * Math.max(0, bottom - top - len);
        pill(w - 9, pos, 3, len, line);
      }
    }
    if (view.message)
      text(
        view.message,
        margin,
        h - (hasComposer ? 80 : 28),
        12,
        amber,
        500,
        w - margin * 2,
      );
    if (hasComposer) {
      pill(boxX, boxY, boxW, 45, panel, line);
      if (command) {
        const blueFill = night ? "#233c64" : "#e3edff",
          blueInk = night ? "#c6dcff" : "#154c9a";
        pill(boxX + 7, boxY + 7, chipW, 31, blueFill);
        text(command.label, boxX + 18, boxY + 22, 13, blueInk, 660, chipW - 15);
        hit(
          {
            label: "Cancel " + command.label + " command",
            invoke: command.cancel,
            disabled: command.busy,
          },
          boxX + 5,
          boxY + 4,
          chipW + 3,
          37,
        );
      } else
        icon(
          {
            label: "Workspace menu",
            glyph: "menu",
            invoke: () => setMenu((v) => !v),
          },
          boxX + 3,
          boxY + 2,
        );
      if (!command && view.voice)
        icon({ ...view.voice, glyph: "mic" }, boxX + boxW - 90, boxY + 2);
      const a = {
        label: command
          ? "Submit " + command.label + " feedback"
          : "Send request",
        glyph: "send",
        disabled: command ? command.busy : view.locked || !draft.trim(),
        invoke: send,
      };
      icon(a, boxX + boxW - 43, boxY + 2);
      if (!command)
        text(
          draft || view.draftHint || "Ask " + productName + "…",
          askRect.x + 4,
          boxY + 22,
          15,
          draft ? fg : muted,
          450,
          askRect.w - 6,
        );
    }
    if (menu && view.menu) {
      const bw = Math.min(250, w - 2 * margin),
        mh = view.menu.length * 42 + 12,
        my = Math.max(54, boxY - mh - 9);
      pill(boxX, my, bw, mh, panel, line);
      for (const [i, a] of view.menu.entries()) {
        const y = my + 6 + i * 42;
        text(a.label, boxX + 17, y + 21, 14, fg, 490, bw - 30);
        hit(
          {
            ...a,
            invoke: () => {
              setMenu(false);
              a.invoke();
            },
          },
          boxX + 2,
          y,
          bw - 4,
          42,
        );
      }
    }
    font(21, 660);
    engine.current.draw(
      {
        productMark,
        agentX: (small ? 54 : 72) + c.measureText(productName).width + 35,
        activity: view.activity ?? 0,
        key: view.key,
        width: w,
        height: h,
        camera,
        angle: hiveAngle,
        night,
        terrain: projected.current.length ? terrain : [],
        hive: comb,
        orbit: !entries.length && !view.hive,
      },
      buffer,
    );
    showControls(hits);
  }, [
    view,
    draft,
    annotation,
    offset,
    scroll,
    terrain,
    comb,
    menu,
    focused,
    night,
    w,
    h,
    dpr,
    gpu,
  ]);
  useEffect(() => {
    const move = (e: KeyboardEvent) => {
      if (
        (e.target as HTMLElement)?.matches("input,textarea,select") ||
        (!maxScroll.current && !scrollHive.current)
      )
        return;
      const by = {
        ArrowDown: 50,
        ArrowUp: -50,
        PageDown: h * 0.65,
        PageUp: -h * 0.65,
      }[e.key];
      if (by) {
        e.preventDefault();
        if (scrollHive.current) scrollHive.current(by);
        else setScroll((y) => Math.max(0, Math.min(maxScroll.current, y + by)));
      }
    };
    window.addEventListener("keydown", move);
    return () => window.removeEventListener("keydown", move);
  }, [h]);
  return (
    <div
      className={"contour" + (night ? " night" : "")}
      style={{ height: h }}
      onWheel={(e) => {
        if (scrollHive.current) {
          if (
            Math.abs(e.deltaY) > 3 &&
            performance.now() - lastPageTurn.current > 170
          ) {
            scrollHive.current(e.deltaY);
            lastPageTurn.current = performance.now();
          }
          return;
        }
        setScroll((y) =>
          Math.max(0, Math.min(maxScroll.current, y + e.deltaY)),
        );
      }}
      onTouchStart={(e) => {
        touch.current = e.touches[0]?.clientY ?? 0;
        wheel.current = scroll;
        drag.current = false;
      }}
      onTouchEnd={(e) => {
        if (drag.current && scrollHive.current) {
          const y = e.changedTouches[0]?.clientY ?? touch.current;
          if (Math.abs(touch.current - y) > 25)
            scrollHive.current(touch.current - y);
        }
      }}
      onTouchMove={(e) => {
        const dy = touch.current - (e.touches[0]?.clientY ?? 0);
        if (Math.abs(dy) > 8) {
          drag.current = true;
          setScroll(
            Math.max(0, Math.min(maxScroll.current, wheel.current + dy)),
          );
        }
      }}
    >
      <canvas
        ref={canvas}
        aria-hidden="true"
        onPointerDown={() => {
          drag.current = false;
        }}
        onClick={(e) => {
          if (drag.current || !projected.current.length) return;
          const bounds = e.currentTarget.getBoundingClientRect();
          const cell = pickHive(
            projected.current,
            e.clientX - bounds.left,
            e.clientY - bounds.top,
          );
          if (cell) view.entries?.[cell.bucket]?.action?.();
        }}
      />
      <div className="sr" role="status" aria-live="polite">
        {view.heading}. {view.subtitle}. {view.message}
      </div>
      <div className="sr">
        <h1>{view.heading}</h1>
        <p>{view.trail}</p>
        {view.entries?.map((e, i) => (
          <p key={i}>
            {e.title}. {e.detail}
            {e.diagram
              ? " " +
                e.diagram.branches
                  .map((b) => b.label + " " + b.count + " records")
                  .join(", ")
              : ""}
          </p>
        ))}
      </div>
      {controls.map((a, i) => (
        <button
          className="hit"
          key={a.label + i}
          aria-label={a.label}
          title={a.label}
          style={rectStyle(a)}
          disabled={a.disabled}
          onFocus={() => focus(a.label)}
          onBlur={() => focus("")}
          onClick={() => {
            if (!drag.current) a.invoke();
            drag.current = false;
          }}
          onPointerDown={() => {
            drag.current = false;
          }}
        >
          {a.label}
        </button>
      ))}
      {hasComposer && (
        <input
          ref={input}
          className="compose"
          data-command={command ? command.label : undefined}
          onFocus={() => focus("")}
          aria-label={
            command ? command.label + " feedback note" : "Ask the agent"
          }
          placeholder={command ? "Add a note…" : undefined}
          readOnly={command?.busy}
          maxLength={command ? 1000 : undefined}
          autoComplete="off"
          style={{
            ...rectStyle(askRect),
            ...(command ? { color: night ? "#f0ece7" : "#272322" } : {}),
          }}
          value={command ? annotation : draft}
          onChange={(e) =>
            command ? setAnnotation(e.target.value) : write(e.target.value)
          }
          onKeyDown={(e) => {
            if (command && e.key === "Escape") {
              e.preventDefault();
              if (!command.busy) command.cancel();
              return;
            }
            if (e.key === "Enter" && !e.nativeEvent.isComposing) {
              e.preventDefault();
              send();
            }
          }}
        />
      )}
      {failure && (
        <div className="device-error" role="alert">
          {failure}
        </div>
      )}
    </div>
  );
}
