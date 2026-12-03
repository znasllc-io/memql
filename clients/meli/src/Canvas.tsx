import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
} from "react";
import {
  dayKey,
  localDay,
  monthGridDays,
  weekLabels,
  type MonthGrid,
} from "./calendar";
import type { CanvasPosition } from "./navigation";
import { graphics, type Terrain } from "./graphics.js";
import { createHiveLayoutCache, pickHiveAt } from "./hiveGeometry.js";
import { receiptLayout, receiptRange, nearestGroup } from "./receipt";
import { fitHive } from "./hiveViewport";
import { HiveCamera, type Plot, type Point } from "./hiveCamera";
import { HivePlot } from "./HivePlot";
import { drawHiveDepth, HiveDepthControl, type HiveDepth } from "./HiveDepth";
import { drawEmptyHive, firstCellOutline } from "./emptyHive";
import {
  branchCount,
  drawDiagram,
  diagramGeometry,
  type Diagram,
} from "./diagram";
import { drawProductMark, productName } from "./identity";
import { ErrorDetails } from "./ErrorDetails";
import { MeliFailure, type MeliMessage } from "./problems";
export interface Action {
  label: string;
  invoke: () => void;
  glyph?: string;
  circle?: boolean;
  currentStep?: boolean;
  expanded?: boolean;
  disabled?: boolean;
}
export interface Entry extends Partial<Terrain> {
  title: string;
  failure?: MeliFailure;
  detail?: string;
  action?: () => void;
  kind?: "utterance" | "answer" | "section" | "group" | "divider";
  inset?: number;
  anchor?: string;
  diagram?: Diagram;
  calendar?: MonthGrid;
  gapBefore?: number;
  compact?: boolean;
}
export interface CanvasView {
  key: string;
  position?: CanvasPosition;
  heading: string;
  wrapHeading?: boolean;
  activity?: number;
  subtitle?: string;
  trail?: string;
  entries?: Entry[];
  hive?: boolean;
  hiveDepth?: HiveDepth;
  emptyHive?: { start?: () => void };
  hiveMap?: { items: Terrain[]; open: (id: string) => void };
  receipt?: { anchor: string; passive?: boolean };
  actionMenu?: Action[];
  actions?: Action[];
  menu?: Action[];
  back?: Action;
  message?: MeliMessage;
  ask?: (text: string) => void;
  command?: {
    label: string;
    purpose?: "filter";
    id: number;
    busy: boolean;
    submit: (note: string) => void;
    cancel: () => void;
  };
  draftHint?: string;
  draftSeed?: string;
  focusComposer?: boolean;
  locked?: boolean;
  badge?: number;
  hiveHome?: Action;
  viewNotifications?: () => void;
  context?: string;
  voice?: Action;
}
type Rect = { x: number; y: number; w: number; h: number };
type Hit = Action &
  Rect & {
    hiveGroup?: number;
    firstCell?: { clipPath: string; caption: Rect };
  };
const firstWorkLabel = "Start your first work item";
const rectStyle = (r: Rect): CSSProperties => ({
  left: r.x,
  top: r.y,
  width: r.w,
  height: r.h,
});
function firstWorkHit(
  outline: Point[],
  origin: Point,
  caption: Rect,
  start: () => void,
): Hit {
  const action = { label: firstWorkLabel, invoke: start };
  if (!outline.length) return { ...action, ...caption };
  const xs = outline.map((p) => p.x),
    ys = outline.map((p) => p.y);
  const left = Math.min(...xs),
    top = Math.min(...ys);
  const x = origin.x + left,
    y = origin.y + top;
  const vertices = outline.map((p) => `${p.x - left}px ${p.y - top}px`);
  return {
    ...action,
    x,
    y,
    w: Math.max(...xs) - left,
    h: Math.max(...ys) - top,
    firstCell: {
      clipPath: `polygon(${vertices.join(", ")})`,
      caption: { ...caption, x: caption.x - x, y: caption.y - y },
    },
  };
}
function useSize() {
  const [size, set] = useState(() => ({
    w: innerWidth,
    h: innerHeight,
    zoomed: false,
    dpr: devicePixelRatio,
  }));
  useLayoutEffect(() => {
    const viewport = window.visualViewport;
    const resize = () =>
      set({
        w: innerWidth,
        h: viewport
          ? Math.round(viewport.height * viewport.scale)
          : innerHeight,
        zoomed: (viewport?.scale ?? 1) > 1,
        dpr: devicePixelRatio,
      });
    resize();
    window.addEventListener("resize", resize);
    viewport?.addEventListener("resize", resize);
    return () => {
      window.removeEventListener("resize", resize);
      viewport?.removeEventListener("resize", resize);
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
    for (const word of paragraph.trim().split(/\s+/)) {
      if (line) {
        const next = line + " " + word;
        if (ctx.measureText(next).width <= width) {
          line = next;
          continue;
        }
        result.push(line);
        line = "";
      }
      if (ctx.measureText(word).width <= width) {
        line = word;
        continue;
      }
      // Long identifiers and text without spaces still wrap at the canvas edge.
      for (const c of word) {
        if (line && ctx.measureText(line + c).width > width) {
          result.push(line);
          line = "";
        }
        line += c;
      }
    }
    result.push(line);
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
  camera: "M3 7h4l2-3h6l2 3h4v13H3z M16 13a4 4 0 1 1-8 0 4 4 0 0 1 8 0Z",
  orbit: "M3 15C-1 8 17 1 21 8s-13 17-18 7ZM9 12a3 3 0 1 0 6 0a3 3 0 1 0-6 0",
  pan: "M2 12h20M12 2v20M2 12l3-3M2 12l3 3M22 12l-3-3M22 12l-3 3M12 2l-3 3M12 2l3 3M12 22l-3-3M12 22l3-3",
  plus: "M4 12h16M12 4v16",
  minus: "M4 12h16",
  fit: "M3 9V3h6M15 3h6v6M21 15v6h-6M9 21H3v-6",
  mic: "M9 6a3 3 0 0 1 6 0v6a3 3 0 0 1-6 0ZM5 11a7 7 0 0 0 14 0M12 18v4",
};
export function Canvas({ view }: { view: CanvasView }) {
  const [details, show] = useState<{ key: string; failure: MeliFailure }>();
  const open = (failure: MeliFailure) => show({ key: view.key, failure });
  const notice = view.message instanceof MeliFailure ? view.message : undefined;
  const entries = view.entries?.some((entry) => entry.failure)
    ? view.entries.flatMap((entry) => {
        const failure = entry.failure;
        return failure
          ? [
              entry,
              {
                title: "Error details",
                action: () => open(failure),
                compact: true,
              },
            ]
          : [entry];
      })
    : view.entries;
  return (
    <>
      <CanvasSurface
        view={{
          ...view,
          entries,
          message:
            typeof view.message === "string" ? view.message : notice?.message,
          actions: notice
            ? [
                ...(view.actions ?? []),
                { label: "Error details", invoke: () => open(notice) },
              ]
            : view.actions,
        }}
      />
      {details?.key === view.key && (
        <ErrorDetails failure={details.failure} close={() => show(undefined)} />
      )}
    </>
  );
}

function CanvasSurface({
  view,
}: {
  view: Omit<CanvasView, "message"> & { message?: string };
}) {
  const surface = useRef<HTMLDivElement>(null),
    canvas = useRef<HTMLCanvasElement>(null),
    engine = useRef<ReturnType<typeof graphics> | null>(null),
    texture = useRef<HTMLCanvasElement | null>(null),
    input = useRef<HTMLInputElement>(null);
  const { w, h, dpr, zoomed } = useSize();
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
    [introScroll, setIntroScroll] = useState(0),
    [offset, setOffset] = useState(0),
    [menu, setMenu] = useState(false),
    [actionsOpen, setActionsOpen] = useState(false),
    [focused, focus] = useState("");
  useLayoutEffect(() => {
    if (view.draftSeed && !view.position?.draftSeeded) {
      write(view.draftSeed);
      if (view.position) view.position.draftSeeded = true;
    }
  }, [view.key, view.draftSeed, view.position]);
  const terrain = useMemo(
    () =>
      view.hiveMap?.items ??
      (view.hive
        ? (view.entries ?? []).map((e) => ({
            key: e.key!,
            group: e.group,
            hiveKind: e.hiveKind!,
            status: e.status ?? -1,
          }))
        : []),
    [view.hiveMap?.items, view.hive, view.entries],
  );
  const [getHiveLayout] = useState(createHiveLayoutCache);
  const comb = getHiveLayout(terrain);
  const [hiveCamera] = useState(
    () =>
      new HiveCamera((framing, angle, elevation) =>
        engine.current?.moveHive(framing, angle, elevation),
      ),
  );
  const [plotBounds, setPlotBounds] = useState<Plot | null>(null);
  const [cameraTools, setCameraTools] = useState(false);
  const [panMode, setPanMode] = useState(false);
  const [overFirstCell, setOverFirstCell] = useState(false);
  const [depthPreview, setDepthPreview] = useState<number | null>(null);
  const [depthFocused, setDepthFocused] = useState(false);
  const short = h < 620;
  const bodyEdge = short ? 62 : small ? 68 : 76;
  const hiveHeadingY = bodyEdge + (short ? 14 : small ? 18 : 25);
  const hiveSubtitleY = hiveHeadingY + (short ? 25 : small ? 32 : 43);
  const depth = view.hiveDepth;
  const hasHive = !!view.hive && terrain.length > 0;
  const cameraSpace = hasHive ? 56 : 0;
  const railBesideHeading = w >= 900 || (short && w >= 600);
  const railWidth = Math.min(
    w - margin * 2,
    40 + 55 * ((depth?.stops.length ?? 1) - 1),
  );
  const depthBox: Plot | null =
    view.hive && depth && depth.stops.length > 1
      ? {
          x: railBesideHeading ? w - margin - railWidth - cameraSpace : margin,
          y: railBesideHeading ? hiveHeadingY - 7 : hiveSubtitleY + 12,
          w: railWidth,
          h: 44,
        }
      : null;
  function cellAt(point: Point) {
    return pickHiveAt(
      comb,
      hiveCamera.camera,
      hiveCamera.pose.angle,
      hiveCamera.pose.elevation,
      point.x,
      point.y,
    );
  }
  const clearHiveHighlight = useCallback(
    () => engine.current?.highlightHive(0),
    [],
  );
  const scrollHive = useRef<((delta: number) => void) | null>(null);
  const lastPageTurn = useRef(0);
  function showHiveRow(index: number) {
    if (view.position) view.position.hiveRow = index;
    setOffset(index);
  }
  const [annotation, setAnnotation] = useState("");
  const command = view.command,
    hasComposer = !!(view.ask || command);
  useLayoutEffect(() => {
    setAnnotation("");
    if (command) input.current?.focus({ preventScroll: true });
  }, [command?.id]);
  const receiptIndex = useMemo(() => {
    if (!view.receipt) return null;
    const ctx = document.createElement("canvas").getContext("2d");
    if (ctx)
      ctx.font = (small ? "15" : "16") + "px Inter, system-ui, sans-serif";
    return receiptLayout(
      view.entries ?? [],
      small,
      ctx
        ? (s) => wrapped(ctx, s, Math.min(w - 2 * margin - 36, 950) - 32)
        : undefined,
    );
  }, [view.entries, !!view.receipt, w, small, margin]);
  const previousReceipt = useRef<{
    index: ReturnType<typeof receiptLayout>;
    key: string;
  } | null>(null);
  const anchorMemory = useRef("");
  const [visibleRows, showRows] = useState({ from: 0, to: 0 });
  useEffect(() => {
    setActionsOpen(false);
  }, [view.key]);
  useEffect(() => {
    if (!actionsOpen) return;
    const close = (e: KeyboardEvent) => {
      if (e.key === "Escape") setActionsOpen(false);
    };
    window.addEventListener("keydown", close);
    return () => window.removeEventListener("keydown", close);
  }, [actionsOpen]);
  const introLimit = useRef(0),
    scrollPosition = useRef(0);
  scrollPosition.current = introScroll + scroll;
  const maxScroll = useRef(0),
    swipe = useRef<{ id: number; x: number; y: number; origin: number } | null>(
      null,
    ),
    drag = useRef(false);
  function moveDocument(target: number) {
    const intro = introLimit.current;
    const total = Math.max(0, Math.min(target, intro + maxScroll.current));
    scrollPosition.current = total;
    setIntroScroll(Math.min(total, intro));
    setScroll(Math.max(0, total - intro));
  }
  useLayoutEffect(() => {
    const node = canvas.current!;
    function init() {
      try {
        engine.current = graphics(node);
        texture.current = document.createElement("canvas");
        setFailure("");
        setGpu((n) => n + 1);
      } catch (e) {
        setFailure("unsupported");
        console.warn("Meli could not initialize its graphics renderer", e);
      }
    }
    init();
    const lost = (e: Event) => {
      e.preventDefault();
      engine.current?.dispose();
      engine.current = null;
      setFailure("disconnected");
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
    previousReceipt.current = null;
    const saved = view.position?.receipt;
    setScroll(saved?.key === view.key ? saved.offset : 0);
    setIntroScroll(saved?.key === view.key ? saved.intro : 0);
    setOffset(view.hive ? (view.position?.hiveRow ?? 0) : 0);
    swipe.current = null;
    setMenu(false);
    setCameraTools(false);
    setOverFirstCell(false);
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
      ? Math.max(
          0,
          boxW -
            chipW -
            69 -
            (command.purpose === "filter" && view.voice ? 43 : 0),
        )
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
      density = Math.min(
        2,
        dpr,
        Math.sqrt(4e6 / (w * h)),
        (engine.current.maxSurfaceSize ?? Infinity) / Math.max(w, h),
      );
    const pixelWidth = Math.round(w * density),
      pixelHeight = Math.round(h * density);
    // Resizing clears the visible WebGL framebuffer, even at the same size.
    for (const surface of [canvas.current, buffer]) {
      if (surface.width !== pixelWidth) surface.width = pixelWidth;
      if (surface.height !== pixelHeight) surface.height = pixelHeight;
    }
    const c = buffer.getContext("2d")!;
    c.save();
    c.clearRect(0, 0, pixelWidth, pixelHeight);
    c.setTransform(density, 0, 0, density, 0, 0);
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
    let chromeOffset = 0,
      chromeClip = 0;
    function hit(
      a: Action & { hiveGroup?: number },
      x: number,
      y: number,
      bw: number,
      bh: number,
    ) {
      const start = Math.max(chromeClip, y - chromeOffset),
        end = y - chromeOffset + bh;
      if (end <= start) return;
      hits.push({ ...a, x, y: start, w: bw, h: end - start });
      if (focused === a.label) {
        c.strokeStyle = accent;
        c.lineWidth = 2;
        if (a.circle) {
          c.beginPath();
          c.arc(x + bw / 2, y + bh / 2, 9, 0, Math.PI * 2);
          c.stroke();
        } else c.strokeRect(x + 1, y + 1, bw - 2, bh - 2);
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
    drawProductMark(c, productMark.x, productMark.y, productMark.size, fg);
    text(productName, small ? 54 : 72, 31, 21, fg, 660);
    const hrx = w - (view.viewNotifications ? 96 : 54);
    if (view.hiveHome && !view.hive) {
      const homeX = hrx - 64;
      pill(homeX, 16, 58, 29, panel, line);
      text("Hive", homeX + 16, 31, 13, fg, 560);
      hit(view.hiveHome, homeX, 8, 58, 44);
    }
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
    // Global controls occupy the first 52 CSS pixels. The content navigation
    // has its own 44-pixel targets, spacing, and alignment with the document.
    const trailY = short ? 84 : small ? 94 : 107;
    const headerScroll = view.hive ? 0 : introScroll;
    c.save();
    c.beginPath();
    c.rect(0, bodyEdge, w, Math.max(1, h - bodyEdge));
    c.clip();
    c.translate(0, -headerScroll);
    chromeOffset = headerScroll;
    chromeClip = bodyEdge;
    let trailX = margin;
    if (view.back && !view.hive) {
      const backText =
        view.back.label === "Zoom out one level" ? "Zoom out" : "Back";
      const backWidth = backText === "Back" ? 69 : 91,
        by = trailY - 22;
      c.save();
      c.translate(margin + 1, trailY - 8);
      c.scale(0.69, 0.69);
      c.strokeStyle = muted;
      c.lineWidth = 1.8;
      c.lineCap = "round";
      c.lineJoin = "round";
      c.stroke(new Path2D(symbols.back));
      c.restore();
      text(backText, margin + 22, trailY, 13, fg, 550, backWidth - 22);
      hit(view.back, margin - 3, by, backWidth, 44);
      trailX += backWidth + 11;
    }
    if (view.trail && !view.hive)
      text(
        view.trail,
        trailX,
        trailY,
        short ? 12 : 13,
        muted,
        520,
        w - margin - trailX,
      );
    const headingWidth =
      depthBox && railBesideHeading
        ? depthBox.x - margin - 24
        : w - margin * 2 - cameraSpace;
    let headingSize = short ? 24 : small ? 31 : 46;
    font(headingSize, 530);
    if (view.hive && !view.wrapHeading) {
      const width = c.measureText(view.heading).width;
      if (width > headingWidth) {
        headingSize = Math.max(
          20,
          Math.floor((headingSize * headingWidth) / width),
        );
      }
    }
    font(headingSize, 530);
    const headingLines = view.wrapHeading
      ? wrapped(c, view.heading, headingWidth)
      : [view.heading];
    const headingStep = headingSize + 4;
    const extraHeadingHeight = (headingLines.length - 1) * headingStep;
    headingLines.forEach((line, i) => {
      text(
        line,
        margin,
        (view.hive ? hiveHeadingY : trailY + (short ? 32 : small ? 42 : 53)) +
          i * headingStep,
        headingSize,
        fg,
        530,
        headingWidth,
      );
    });
    if (view.subtitle)
      text(
        view.subtitle,
        margin,
        (view.hive ? hiveSubtitleY : trailY + (short ? 55 : small ? 75 : 96)) +
          extraHeadingHeight,
        small ? 13 : 15,
        muted,
        450,
        headingWidth,
      );
    if (depth && depthBox) {
      drawHiveDepth(c, depthBox, depth, depthPreview, depthFocused, {
        fg,
        muted,
        line,
        paper: night ? "#100f10" : "#f6f3ed",
        accent: blue,
      });
    }
    if (hasHive) {
      const cameraX = w - margin - 44;
      const cameraY = Math.max(bodyEdge, hiveHeadingY - 20);
      pill(cameraX, cameraY, 44, 40, panel, line);
      icon(
        {
          label: "Hive camera controls",
          glyph: "camera",
          expanded: cameraTools,
          invoke: () => setCameraTools((v) => !v),
        },
        cameraX,
        cameraY,
        44,
      );
    }
    let top =
      trailY +
      extraHeadingHeight +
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
    if (view.hive) {
      top =
        (view.subtitle ? hiveSubtitleY : hiveHeadingY) +
        extraHeadingHeight +
        (short ? 16 : 22);
      if (depthBox) top = Math.max(top, depthBox.y + depthBox.h + 4);
    }
    const introSize = view.hive ? 0 : Math.max(0, top - bodyEdge);
    const actions: Action[] = [
      ...(view.actions ?? []),
      ...(view.actionMenu?.length
        ? [
            {
              label: "Actions",
              expanded: actionsOpen,
              invoke: () => setActionsOpen((v) => !v),
            },
          ]
        : []),
    ];
    let actionsAt = { x: margin, y: top };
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
        if (a.label === "Actions") actionsAt = { x, y: y + 33 - headerScroll };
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
    c.restore();
    chromeOffset = 0;
    chromeClip = 0;
    top -= headerScroll;
    const bottom = h - (hasComposer ? 91 : 44) - (view.message ? 23 : 0);
    // Measure from the expanded header so the end stays put throughout a swipe.
    function fitScroll(contentHeight: number, lastAnchor = 0) {
      const overflow = Math.max(0, top + headerScroll + contentHeight - bottom);
      const intro = lastAnchor > 0 ? introSize : Math.min(introSize, overflow);
      introLimit.current = intro;
      maxScroll.current = Math.max(0, overflow - intro, lastAnchor);
      if (introScroll > intro) setIntroScroll(intro);
    }
    const entries = view.entries ?? [];
    let camera = { centerX: w / 2, centerY: (top + bottom) / 2, scale: 1 };
    let bounds: Plot | null = null;
    scrollHive.current = null;
    if (hasHive) {
      const fullWidth = Math.min(w - margin * 2, 1050),
        origin = (w - fullWidth) / 2;
      // In landscape the keyboard and fixed chrome can leave only one row of
      // height. Give the mesh and the row list their own columns in that case.
      const landscape = h < 540 && w >= 530 && w > h * 1.25;
      const graphicWidth = landscape ? fullWidth * 0.5 : fullWidth;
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
              short ? 230 : 480,
              available * (entries.length > 1 ? 0.64 : 0.78),
              available - (entries.length ? rowHeight + pageFooter : 0) - 25,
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
      const lastPage =
        Math.max(0, Math.ceil(entries.length / perPage) - 1) * perPage;
      const from = Math.min(Math.floor(offset / perPage) * perPage, lastPage);
      const to = Math.min(from + perPage, entries.length);
      const changePage = (delta: number) => {
        const next = Math.max(
          0,
          Math.min(
            lastPage,
            from + Math.sign(delta) * perPage,
          ),
        );
        if (next !== from) showHiveRow(next);
      };
      if (paged) scrollHive.current = changePage;
      if (graphicHeight > 5) {
        const controls: Action[] = [
          {
            label: "Zoom 3D model out",
            glyph: "minus",
            invoke: () => hiveCamera.zoom(0.8),
          },
          {
            label: "Zoom 3D model in",
            glyph: "plus",
            invoke: () => hiveCamera.zoom(1.25),
          },
          {
            label: panMode ? "Switch to orbit" : "Switch to pan",
            glyph: panMode ? "orbit" : "pan",
            invoke: () => setPanMode((v) => !v),
          },
          {
            label: "Fit Hive to view",
            glyph: "fit",
            invoke: () => hiveCamera.reset(),
          },
        ];
        const showControls =
          cameraTools && graphicHeight >= 44 && graphicWidth >= 132;
        // Reserve a separate band for the camera tools. On a shallow landscape
        // screen move that band to the side so the Hive keeps its full height.
        const shallow = graphicHeight < 100;
        const step = Math.min(
          44,
          (graphicWidth - (shallow ? 44 : 0)) / controls.length,
        );
        const toolWidth = showControls ? step * controls.length : 0;
        const topInset = showControls && !shallow ? 44 : 0;
        bounds = {
          x: origin,
          y: top + topInset,
          w: graphicWidth - (shallow ? toolWidth : 0),
          h: graphicHeight - topInset,
        };
        const plot = bounds;
        hiveCamera.mount(
          view.key,
          plot,
          (angle, elevation) =>
            fitHive(
              comb,
              plot.x + plot.w * 0.06,
              plot.y + 4,
              plot.w * 0.88,
              Math.max(1, plot.h - 8),
              angle,
              elevation,
            ),
          view.position,
        );
        camera = hiveCamera.camera;
        if (showControls) {
          const x = origin + graphicWidth - toolWidth;
          pill(x, top, toolWidth, 40, panel, line);
          controls.forEach((a, i) => icon(a, x + i * step, top, step));
        }
      }
      if (graphicHeight > 50) {
        const labels = [
          ["Finished", muted],
          ["In progress", blue],
          ["Needs attention", amber],
          ...(terrain.some((t) => t.status === 3)
            ? [["Planned", night ? "#a5c8bf" : "#426e64"]]
            : []),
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
          ink =
            e.status === 2
              ? amber
              : e.status === 1
                ? blue
                : e.status === 3
                  ? night
                    ? "#a5c8bf"
                    : "#426e64"
                  : muted;
        c.strokeStyle = ink;
        c.fillStyle = ink;
        c.lineWidth = 1.5;
        c.beginPath();
        if (e.status === 3) {
          c.roundRect(left + 1, y + 12, 10, 9, 2);
          c.moveTo(left + 1, y + 15);
          c.lineTo(left + 11, y + 15);
          c.stroke();
        } else if (e.status === 2) {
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
            {
              label: e.title + " · " + (e.detail || "Open"),
              invoke: e.action,
              hiveGroup: comb.groups.get(e.group ?? e.key ?? ""),
            },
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
      introLimit.current = 0;
      maxScroll.current = 0;
    } else if (view.emptyHive) {
      introLimit.current = 0;
      maxScroll.current = 0;
      const available = bottom - top;
      if (available >= 48) {
        const start = view.emptyHive.start;
        const emphasized =
          !!start &&
          !menu &&
          !actionsOpen &&
          (overFirstCell || focused === firstWorkLabel);
        const captionH = start ? 35 : 0;
        const artH = Math.min(
          280,
          (w - margin * 2) / 1.45,
          Math.max(0, available - captionH - 6),
        );
        const artW = Math.min(w - margin * 2, 524, artH * 1.95);
        const groupH = artH + captionH;
        const x = (w - artW) / 2,
          y = top + (available - groupH) / 2;
        if (artH >= 24) {
          c.save();
          c.translate(x, y);
          drawEmptyHive(
            c,
            artW,
            artH,
            night,
            emphasized,
            window.matchMedia("(prefers-reduced-motion: reduce)").matches,
          );
          c.restore();
        }
        if (start) {
          const labelY = y + artH + captionH / 2;
          const size = small ? 13 : 14;
          font(size, 540);
          const labelW = c.measureText(firstWorkLabel).width;
          const labelX = (w - labelW - 22) / 2;
          text(
            firstWorkLabel,
            labelX,
            labelY,
            size,
            emphasized ? fg : muted,
            540,
          );
          c.save();
          c.strokeStyle = emphasized ? fg : muted;
          c.lineWidth = 1.4;
          c.lineCap = "round";
          c.lineJoin = "round";
          c.translate(labelX + labelW + (emphasized ? 12 : 9), labelY);
          c.beginPath();
          c.moveTo(0, 0);
          c.lineTo(10, 0);
          c.moveTo(6, -4);
          c.lineTo(10, 0);
          c.lineTo(6, 4);
          c.stroke();
          c.restore();
          if (focused === firstWorkLabel) {
            c.strokeStyle = blue;
            c.lineWidth = 1.5;
            c.beginPath();
            c.roundRect(labelX - 10, labelY - 15, labelW + 44, 30, 15);
            c.stroke();
          }
          if (!actionsOpen && !menu) {
            const caption = {
              x: labelX - 11,
              y: labelY - 22,
              w: labelW + 44,
              h: 44,
            };
            hits.push(
              firstWorkHit(
                artH >= 24 ? firstCellOutline(artW, artH) : [],
                { x, y },
                caption,
                start,
              ),
            );
          }
        }
      }
    } else if (view.receipt && receiptIndex) {
      const height = Math.max(1, bottom - top),
        column = Math.min(w - margin * 2 - 36, 950),
        groups = receiptIndex.groups;
      fitScroll(receiptIndex.height, groups.at(-1)?.y);
      const old = previousReceipt.current;
      const changedView = !old || old.key !== view.key;
      const newAnchor =
        changedView || anchorMemory.current !== view.receipt.anchor;
      const saved = view.position?.receipt;
      const restoration = saved?.key === view.key && changedView;
      let y = changedView ? 0 : scroll;
      const follow =
        !view.receipt.passive ||
        !old ||
        old.key !== view.key ||
        scroll >= (old.index.groups.at(-1)?.y ?? 0) - 1;
      if (restoration) y = saved.offset;
      if (
        newAnchor &&
        follow &&
        !restoration &&
        (receiptIndex.anchors.get(view.receipt.anchor) ?? 0) > 0 &&
        introScroll !== introSize
      )
        setIntroScroll(introSize);
      if (!restoration && newAnchor && follow)
        y = receiptIndex.anchors.get(view.receipt.anchor) ?? y;
      else if (old && old.index !== receiptIndex && old.key === view.key) {
        const group = old.index.groups[nearestGroup(old.index.groups, scroll)];
        if (group && receiptIndex.anchors.has(group.key))
          y = scroll + (receiptIndex.anchors.get(group.key)! - group.y);
      }
      const offset = Math.min(maxScroll.current, Math.max(0, y));
      previousReceipt.current = { key: view.key, index: receiptIndex };
      anchorMemory.current = view.receipt.anchor;
      if (offset !== scroll) setScroll(offset);
      // Browser history tracks the journey step. Saving every wheel tick via
      // replaceState can exhaust the browser's History API rate limit.
      if (view.position)
        view.position.receipt = {
          key: view.key,
          offset,
          intro: restoration
            ? saved.intro
            : Math.min(introScroll, introLimit.current),
        };
      const visible = receiptRange(receiptIndex, offset, height);
      if (visible.from !== visibleRows.from || visible.to !== visibleRows.to)
        showRows(visible);
      c.save();
      c.beginPath();
      c.rect(margin, top, column, height);
      c.clip();
      for (let i = visible.from; i < visible.to; i++) {
        const row = entries[i]!,
          y = top + receiptIndex.offsets[i]! - offset;
        const rh =
          (receiptIndex.offsets[i + 1] ?? receiptIndex.height) -
          receiptIndex.offsets[i]!;
        if (row.kind === "divider") {
          const middle = margin + column / 2,
            half = Math.min(column * 0.38, 170);
          const shade = c.createLinearGradient(
            middle - half,
            y,
            middle + half,
            y,
          );
          shade.addColorStop(0, "transparent");
          shade.addColorStop(0.5, muted);
          shade.addColorStop(1, "transparent");
          c.fillStyle = shade;
          c.fillRect(middle - half, y + 18, 2 * half, 1);
          c.beginPath();
          c.arc(middle, y + 18, 2.5, 0, Math.PI * 2);
          c.fillStyle = fg;
          c.fill();
          continue;
        }
        const lines = receiptIndex.lines.get(i);
        if (lines) {
          const spacing = small ? 20 : 22;
          const start = Math.max(0, Math.floor((top - y - 16) / spacing)),
            end = Math.min(lines.length, Math.ceil((bottom - y) / spacing));
          for (let n = start; n < end; n++)
            text(
              lines[n]!,
              margin + 4,
              y + 16 + n * spacing,
              small ? 15 : 16,
              fg,
              460,
              column - 16,
            );
          if (row.detail)
            text(
              row.detail,
              margin + 4,
              y + rh - 14,
              12,
              muted,
              450,
              column - 16,
            );
          continue;
        }
        const section = row.kind === "section";
        text(
          row.title,
          margin + 4,
          y + (section ? 20 : 17),
          section ? 13 : small ? 15 : 16,
          section ? muted : fg,
          section ? 640 : 520,
          column - 32,
        );
        if (row.detail)
          text(
            row.detail,
            margin + 4,
            y + rh - 16,
            small ? 12 : 13,
            muted,
            440,
            column - 33,
          );
        if (row.action) {
          const minY = Math.max(top, y),
            maxY = Math.min(bottom, y + rh);
          if (maxY > minY) {
            text("›", margin + column - 15, y + rh / 2, 16, muted);
            hit(
              {
                label: row.title + " · " + (row.detail ?? "Open"),
                invoke: row.action,
              },
              margin,
              minY,
              column,
              maxY - minY,
            );
          }
        }
      }
      c.restore();
      if (groups.length) {
        const centerY = (top + bottom) / 2,
          cx = w - Math.max(16, margin * 0.48),
          active = nearestGroup(groups, offset + 1);
        const neighbors = height >= 210 ? 2 : height >= 90 ? 1 : 0,
          step = Math.min(44, Math.max(27, height / 5));
        for (let rel = -neighbors; rel <= neighbors; rel++) {
          const index = active + rel,
            g = groups[index];
          if (!g) continue;
          const yy = centerY + rel * step;
          c.beginPath();
          c.arc(cx, yy, rel === 0 ? 4.7 : 3.8, 0, Math.PI * 2);
          c.strokeStyle = muted;
          c.fillStyle = fg;
          c.lineWidth = 1;
          rel === 0 ? c.fill() : c.stroke();
          hit(
            {
              label:
                (rel === 0 ? "Current group " : "Go to group ") +
                (index + 1) +
                " of " +
                groups.length +
                " · " +
                g.label,
              circle: true,
              currentStep: rel === 0,
              invoke: () => {
                setIntroScroll(index === 0 ? 0 : introLimit.current);
                setScroll(g.y);
              },
            },
            cx - 15,
            yy - step / 2,
            30,
            step,
          );
        }
      }
    } else {
      const column = Math.min(w - 2 * margin, 950);
      let yy = top - scroll;
      c.save();
      c.beginPath();
      c.rect(margin, top, column, Math.max(0, bottom - top));
      c.clip();
      for (const [i, e] of entries.entries()) {
        yy += e.gapBefore ?? 0;
        if (e.calendar) {
          const { month, counts, open } = e.calendar;
          const { days, offset: first } = monthGridDays(month);
          const cw = Math.min(column / 7, 96),
            rh = Math.max(44, Math.min(58, cw));
          const gridWidth = cw * 7,
            left = margin + (column - gridWidth) / 2;
          const current = dayKey(new Date());
          for (const [i, name] of weekLabels.entries())
            text(
              name,
              left + i * cw + 7,
              yy + 12,
              small ? 11 : 13,
              muted,
              530,
              cw - 8,
            );
          for (const [i, day] of days.entries()) {
            const index = i + first,
              x = left + (index % 7) * cw,
              y = yy + 28 + Math.floor(index / 7) * rh;
            const start = Math.max(top, y),
              end = Math.min(bottom, y + rh);
            if (end <= start) continue;
            const count = counts.get(day) || 0;
            if (day === current)
              pill(x + 1, y + 2, cw - 3, rh - 4, panel, line);
            text(
              String(i + 1),
              x + 7,
              y + 15,
              small ? 14 : 16,
              fg,
              day === current ? 660 : 480,
              cw - 8,
            );
            if (count) {
              c.beginPath();
              c.fillStyle = accent;
              c.arc(x + 10, y + rh - 13, 2.5, 0, Math.PI * 2);
              c.fill();
              text(String(count), x + 18, y + rh - 13, 11, muted, 530, cw - 20);
            }
            const label = localDay(day).toLocaleDateString(undefined, {
              month: "long",
              day: "numeric",
              year: "numeric",
            });
            hit(
              {
                label:
                  label +
                  " · " +
                  count +
                  (count === 1 ? " work item" : " work items"),
                invoke: () => open(day),
              },
              x,
              start,
              cw,
              end - start,
            );
          }
          yy += 28 + Math.ceil((first + days.length) / 7) * rh + 8;
          continue;
        }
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
                  label: b.label + " · " + branchCount(diagram, b),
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
          group = e.kind === "group",
          inset = e.inset ?? 0,
          size = group ? (small ? 16 : 18) : section ? 12 : small ? 15 : 17;
        font(size, group ? 650 : section ? 610 : 500);
        const lines = wrapped(
          c,
          e.title,
          column - inset - (e.action ? 35 : 14),
        );
        font(13);
        const sub = e.detail ? wrapped(c, e.detail, column - inset - 28) : [];
        const height = Math.max(
          group ? 42 : section ? 35 : e.compact ? 46 : 58,
          lines.length * (size + 6) +
            sub.length * 19 +
            (e.compact ? 8 : isText ? 22 : 21),
        );
        if (yy + height > top && yy < bottom) {
          let ty = yy + 14;
          for (const s of lines) {
            text(
              s,
              margin + 4 + inset,
              ty,
              size,
              section ? accent : fg,
              group ? 650 : section ? 630 : 500,
            );
            ty += size + 6;
          }
          for (const s of sub) {
            text(
              s,
              margin + 4 + inset,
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
        }
        yy += height;
      }
      c.restore();
      fitScroll(yy + scroll - top);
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
      if ((!command || command.purpose === "filter") && view.voice)
        icon({ ...view.voice, glyph: "mic" }, boxX + boxW - 90, boxY + 2);
      const a = {
        label: command
          ? command.purpose === "filter"
            ? "Apply " + command.label + " filter"
            : "Submit " + command.label + " feedback"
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
    if (actionsOpen && view.actionMenu?.length) {
      // This transient menu is drawn over the receipt; remove covered row
      // targets so focus and pointer activation stay in the visible menu.
      const x = Math.min(
          actionsAt.x,
          w - margin - Math.min(252, w - 2 * margin),
        ),
        bw = Math.min(252, w - 2 * margin);
      const opts = view.actionMenu,
        my = Math.min(actionsAt.y, h - 70 - opts.length * 40),
        mh = opts.length * 40 + 8;
      pill(x, my, bw, mh, panel, line);
      for (let i = hits.length - 1; i >= 0; i--) {
        const a = hits[i]!;
        if (a.x < x + bw && a.x + a.w > x && a.y < my + mh && a.y + a.h > my)
          hits.splice(i, 1);
      }
      opts.forEach((a, i) => {
        const y = my + 4 + i * 40;
        text(
          a.label,
          x + 13,
          y + 20,
          13,
          a.disabled ? muted : fg,
          500,
          bw - 26,
        );
        hit(
          {
            ...a,
            invoke: () => {
              setActionsOpen(false);
              a.invoke();
            },
          },
          x,
          y,
          bw,
          40,
        );
      });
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
        angle: hiveCamera.pose.angle,
        elevation: hiveCamera.pose.elevation,
        hiveBounds: bounds ?? undefined,
        night,
        terrain: bounds ? terrain : [],
        hive: comb,
        orbit: !entries.length && !view.hive,
      },
      buffer,
    );
    c.restore();
    setPlotBounds((old) =>
      old?.x === bounds?.x &&
      old?.y === bounds?.y &&
      old?.w === bounds?.w &&
      old?.h === bounds?.h
        ? old
        : bounds,
    );
    showControls(hits);
  }, [
    view,
    draft,
    annotation,
    offset,
    scroll,
    introScroll,
    terrain,
    comb,
    hiveCamera,
    cameraTools,
    overFirstCell,
    depthPreview,
    depthFocused,
    panMode,
    receiptIndex,
    visibleRows,
    actionsOpen,
    menu,
    focused,
    night,
    w,
    h,
    dpr,
    gpu,
  ]);
  useLayoutEffect(() => {
    const node = surface.current!;
    // React delegates wheel listeners passively. The canvas must claim the
    // wheel even at its boundaries, including when it has nothing to scroll.
    const wheel = (e: WheelEvent) => {
      if (e.ctrlKey || (e.target as Element).closest(".device-error")) return;
      if (e.cancelable) e.preventDefault();
      const unit =
        e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? node.clientHeight : 1;
      const delta = e.deltaY * unit;
      if (scrollHive.current) {
        if (
          Math.abs(delta) > 3 &&
          performance.now() - lastPageTurn.current > 170
        ) {
          scrollHive.current(delta);
          lastPageTurn.current = performance.now();
        }
      } else moveDocument(scrollPosition.current + delta);
    };
    node.addEventListener("wheel", wheel, { passive: false });
    return () => node.removeEventListener("wheel", wheel);
  }, []);
  useEffect(() => {
    const move = (e: KeyboardEvent) => {
      const target = e.target;
      if (e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey) return;
      if (
        target instanceof HTMLElement &&
        target !== document.body &&
        target !== document.documentElement &&
        (!surface.current?.contains(target) ||
          target.isContentEditable ||
          target.closest("input, textarea, select, .device-error"))
      )
        return;
      if (!scrollHive.current && (e.key === "Home" || e.key === "End")) {
        e.preventDefault();
        moveDocument(e.key === "Home" ? 0 : Infinity);
        return;
      }
      const by = {
        ArrowDown: 50,
        ArrowUp: -50,
        PageDown: h * 0.65,
        PageUp: -h * 0.65,
      }[e.key];
      if (by) {
        e.preventDefault();
        if (scrollHive.current) scrollHive.current(by);
        else moveDocument(scrollPosition.current + by);
      }
    };
    window.addEventListener("keydown", move);
    return () => window.removeEventListener("keydown", move);
  }, [h]);
  return (
    <div
      ref={surface}
      className={
        "contour" + (night ? " night" : "") + (zoomed ? " zoomed" : "")
      }
      style={{ height: h }}
      onPointerDownCapture={(e) => {
        drag.current = false;
        if (
          !e.isPrimary ||
          e.pointerType === "mouse" ||
          zoomed ||
          (e.target as Element).closest(
            "input, textarea, select, .device-error, .hive-plot",
          )
        ) {
          swipe.current = null;
          return;
        }
        swipe.current = {
          id: e.pointerId,
          x: e.clientX,
          y: e.clientY,
          origin: scrollPosition.current,
        };
      }}
      onPointerMove={(e) => {
        const start = swipe.current;
        if (!start || start.id !== e.pointerId) return;
        const dy = start.y - e.clientY;
        if (!drag.current) {
          if (Math.abs(dy) <= Math.max(8, Math.abs(start.x - e.clientX)))
            return;
          // A moving row may leave the canvas and unmount its hit target.
          // Capture only after a swipe is established so taps still activate it.
          e.currentTarget.setPointerCapture(e.pointerId);
          drag.current = true;
        }
        if (!scrollHive.current) moveDocument(start.origin + dy);
      }}
      onPointerUp={(e) => {
        const start = swipe.current;
        if (start?.id !== e.pointerId) return;
        const dy = start.y - e.clientY;
        if (drag.current && Math.abs(dy) > 25) scrollHive.current?.(dy);
        swipe.current = null;
      }}
      onPointerCancel={() => {
        swipe.current = null;
      }}
    >
      <canvas ref={canvas} aria-hidden="true" />
      {depth && depthBox && !failure && (
        <HiveDepthControl
          box={depthBox}
          depth={depth}
          preview={depthPreview}
          setPreview={setDepthPreview}
          setFocus={setDepthFocused}
        />
      )}
      {plotBounds && view.hive && !failure && (
        <HivePlot
          key={view.key}
          plot={plotBounds}
          camera={hiveCamera}
          pan={panMode}
          clear={clearHiveHighlight}
          pick={(point) => {
            const cell = cellAt(point);
            engine.current?.highlightHive(cell?.groupIndex ?? 0);
            return !!cell;
          }}
          open={(point) => {
            const cell = cellAt(point);
            if (!cell) return;
            if (view.hiveMap) view.hiveMap.open(cell.memberId);
            else view.entries?.[cell.bucket]?.action?.();
          }}
        />
      )}
      {!failure && (
        <>
          <div className="sr" role="status" aria-live="polite">
            {view.heading}. {view.subtitle}. {view.message}
          </div>
          <div className="sr">
            <h1>{view.heading}</h1>
            {!view.hive && <p>{view.trail}</p>}
            {(view.receipt
              ? view.entries?.slice(visibleRows.from, visibleRows.to)
              : view.entries
            )?.map((e, i) => (
              <p key={i}>
                {e.title}. {e.detail}
                {e.diagram
                  ? " " +
                    e.diagram.branches
                      .map((b) => b.label + " " + branchCount(e.diagram!, b))
                      .join(", ")
                  : ""}
              </p>
            ))}
          </div>
          {controls.map((a, i) => (
            <button
              className={a.firstCell ? "hit first-cell-hit" : "hit"}
              key={a.label + i}
              aria-label={a.label}
              aria-current={a.currentStep ? "step" : undefined}
              aria-expanded={a.expanded}
              aria-haspopup={a.expanded === undefined ? undefined : "menu"}
              title={a.label}
              style={rectStyle(a)}
              disabled={a.disabled}
              onPointerEnter={(e) => {
                if (e.pointerType === "touch") return;
                if (a.firstCell) setOverFirstCell(true);
                if (a.hiveGroup) engine.current?.highlightHive(a.hiveGroup);
              }}
              onPointerLeave={() => {
                if (a.firstCell) setOverFirstCell(false);
                if (a.hiveGroup) clearHiveHighlight();
              }}
              onFocus={(e) => {
                if (e.currentTarget.matches(":focus-visible")) focus(a.label);
                if (a.hiveGroup) engine.current?.highlightHive(a.hiveGroup);
              }}
              onBlur={() => {
                focus("");
                if (a.hiveGroup) clearHiveHighlight();
              }}
              onClick={(e) => {
                if (e.detail === 0 || !drag.current) a.invoke();
                drag.current = false;
              }}
            >
              {a.firstCell ? (
                <>
                  <span
                    aria-hidden="true"
                    className="first-cell-shape"
                    style={{ clipPath: a.firstCell.clipPath }}
                  />
                  <span
                    aria-hidden="true"
                    className="first-cell-caption"
                    style={rectStyle(a.firstCell.caption)}
                  />
                </>
              ) : (
                a.label
              )}
            </button>
          ))}
          {hasComposer && (
            <input
              ref={input}
              autoFocus={view.focusComposer}
              className="compose"
              data-command={command ? command.label : undefined}
              onFocus={() => focus("")}
              aria-label={
                command
                  ? command.purpose === "filter"
                    ? command.label + " filter value"
                    : command.label + " feedback note"
                  : "Ask the agent"
              }
              placeholder={
                command
                  ? command.purpose === "filter"
                    ? "Enter value…"
                    : "Add a note…"
                  : undefined
              }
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
        </>
      )}
      {failure && (
        <section className="device-error meli-graphics-status" role="alert">
          <h1>
            {failure === "disconnected"
              ? "Reconnecting graphics"
              : "This device can’t display Meli"}
          </h1>
          <p>
            {failure === "disconnected"
              ? "Meli will restore the canvas when your graphics device reconnects."
              : "Meli needs WebGL 2 to draw the Hive. Enable graphics acceleration in your browser and reload, or open Meli on another device."}
          </p>
        </section>
      )}
    </div>
  );
}
