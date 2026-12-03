import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
} from "react";
import { graphics, type Camera, type Terrain } from "./graphics.js";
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
  terrain?: boolean;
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
    [angle, turn] = useState(-0.12),
    [menu, setMenu] = useState(false),
    [focused, focus] = useState("");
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
    setOffset(0);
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
    drawProductMark(c, small ? 15 : 32, 16, 30, accent);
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
    const trailY = small ? 76 : 89;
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
      trailY + (small ? 42 : 53),
      small ? 31 : 46,
      fg,
      530,
      w - margin * 2,
    );
    if (view.subtitle)
      text(
        view.subtitle,
        margin,
        trailY + (small ? 75 : 96),
        small ? 13 : 15,
        muted,
        450,
        w - margin * 2,
      );
    let top = trailY + (view.subtitle ? (small ? 99 : 123) : small ? 77 : 98);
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
    const entries = view.entries ?? [],
      pageSize = small ? 4 : 6,
      from = Math.max(0, Math.min(offset, Math.max(0, entries.length - 1))),
      visible = entries.slice(from, from + pageSize);
    const terrain = !!view.terrain && visible.length > 0 && bottom - top > 100;
    const camera: Camera = {
      centerX: w / 2,
      centerY: (top + bottom) / 2 + 8,
      scale: Math.max(
        25,
        Math.min((w - 2 * margin) / 3.1, (bottom - top - 35) / 1.35),
      ),
    };
    if (terrain) {
      const weights = visible.map((e) => e.weight ?? 1),
        max = Math.max(1, ...weights);
      visible.forEach((e, i) => {
        const n = visible.length,
          step = n > 1 ? 2.05 / (n - 1) : 1,
          width = Math.min(0.66, Math.max(0.135, step * 0.53)),
          depth = n === 1 ? 0.76 : 0.5;
        const px = (n === 1 ? 0 : -1.025 + step * i) + width * 0.13,
          pz = (n === 1 ? 0 : 0.28 * Math.sin(i * 1.7 + 0.3)) + depth * 0.17,
          py = 0.02 + 0.34 * Math.sqrt((e.weight ?? 1) / max);
        const xv = Math.cos(angle) * px + Math.sin(angle) * pz,
          zv = -Math.sin(angle) * px + Math.cos(angle) * pz,
          d = Math.sin(0.52) * py + Math.cos(0.52) * zv,
          f = 4.8 / (4.8 - 0.37 * d);
        const xx = w / 2 + xv * f * camera.scale,
          yy =
            camera.centerY -
            (Math.cos(0.52) * py - Math.sin(0.52) * zv) * f * camera.scale -
            18;
        font(11, 550);
        const bw = Math.max(
          34,
          Math.min(
            Math.min(small ? 78 : 170, (w - margin * 2) / n),
            c.measureText(e.title).width + 18,
          ),
        );
        pill(xx - bw / 2, yy - 12, bw, 23, panel, line);
        text(e.title, xx - bw / 2 + 8, yy, 11, fg, 550, bw - 14);
        if (e.action)
          hit(
            {
              label: e.title + " · " + (e.detail ?? "Explore"),
              invoke: e.action,
            },
            xx - Math.max(44, bw) / 2,
            yy - 14,
            Math.max(44, bw),
            Math.max(45, Math.min(110, camera.scale * 0.46)),
          );
      });
      text(
        "●  Complete    ◉  In progress    ◆  Needs attention",
        margin,
        bottom - 16,
        small ? 10 : 12,
        muted,
        480,
        w - margin * 2 - 65,
      );
      const rotation = () => turn((a) => a + 0.24);
      icon(
        { label: "Rotate terrain", glyph: "↻", invoke: rotation },
        w - margin - 34,
        bottom - 38,
      );
      if (entries.length > pageSize) {
        icon(
          {
            label: "Earlier terrain",
            glyph: "back",
            disabled: from === 0,
            invoke: () => setOffset(Math.max(0, from - pageSize)),
          },
          w - margin - 114,
          bottom - 38,
        );
        icon(
          {
            label: "More terrain",
            glyph: "next",
            disabled: from + pageSize >= entries.length,
            invoke: () => setOffset(from + pageSize),
          },
          w - margin - 74,
          bottom - 38,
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
        agentX: (small ? 54 : 72) + c.measureText(productName).width + 35,
        activity: view.activity ?? 0,
        key: view.key,
        width: w,
        height: h,
        camera,
        angle,
        night,
        terrain: terrain
          ? visible.map((v) => ({
              weight: v.weight ?? 1,
              status: v.status ?? 0,
            }))
          : [],
        orbit: !entries.length && !terrain,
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
    angle,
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
        !maxScroll.current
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
        setScroll((y) => Math.max(0, Math.min(maxScroll.current, y + by)));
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
        setScroll((y) =>
          Math.max(0, Math.min(maxScroll.current, y + e.deltaY)),
        );
      }}
      onTouchStart={(e) => {
        touch.current = e.touches[0]?.clientY ?? 0;
        wheel.current = scroll;
        drag.current = false;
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
      <canvas ref={canvas} aria-hidden="true" />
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
