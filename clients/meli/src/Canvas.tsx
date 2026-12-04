import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type ChangeEvent,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from "react";
import {
  dayKey,
  localDay,
  monthGridDays,
  weekLabels,
  type MonthGrid,
} from "./calendar";
import { useAppearance, setAppearance } from "./appearance";
import { conversationNeighbors, singleStop, type ViewRail, type RailStops } from "./journeyRail";
import type { CanvasPosition } from "./navigation";
import { graphics, type Terrain } from "./graphics.js";
import { createHiveLayoutCache, pickHiveAt } from "./hiveGeometry.js";
import { receiptLayout, receiptRange, nearestGroup } from "./receipt";
import { fitHive, hivePanes } from "./hiveViewport";
import {
  drawHiveLegend,
  drawHiveStatusMark,
  hiveStatusLabels,
} from "./hiveStatus";
import { HiveCamera, type Plot, type Point } from "./hiveCamera";
import { HivePlot } from "./HivePlot";
import { drawCameraToolbar } from "./hiveCameraTools";
import { drawHiveDepth, HiveDepthControl, type HiveDepth } from "./HiveDepth";
import { CanvasRange } from "./CanvasRange";
import { drawActionStrip, HiveActionStrip, stripLayout, type HiveToolbar } from "./HiveActionStrip";
import { drawPeriodGrid, type PeriodGrid } from "./periodCalendar";
import { drawWorkControls, layoutWorkControls, type WorkControls, type WorkControlsLayout } from "./workControls";
import { drawFeedbackGlyph, feedbackButtons, feedbackHeader } from "./workFeedback";
import { deckRail, railGeometry, type RailGeometry } from "./deckRail";
import { collectionHeading, collectionSectionGap, drawCollectionHeading, type CollectionHeading } from "./collectionHeading";
import { paragraphFont, paragraphLeading, paragraphLines } from "./paragraphPages";
import { inlineScrollMask, paintScrollFade, scrollFadeEdges } from "./scrollFade";
import { conversationMessages, paintConversation, paintConversationMessage, scrollInset, type SegmentLinks, type Speaker } from "./conversationLayout";
import { continuationActions, DeckMeasureCache, layoutChoiceDeck, type ChoiceDeck } from "./choiceDeck";
import type { DeckFrame } from "./graphics.js";
import { drawChoices, layoutChoices, type WorkChoices, type ChoicesLayout } from "./workChoices";
import {
  drawWorkPosition, drawScrollPosition, leftScrollTrack,
  workRailInset,
  workRangeText,
  type WorkWindow,
} from "./workListPosition";
import { drawEmptyHive, firstCellOutline } from "./emptyHive";
import {
  branchCount,
  drawDiagram,
  diagramGeometry,
  type Diagram,
} from "./diagram";
import { drawProductMark, productName } from "./identity";
import { MeliFailure, type MeliMessage } from "./problems";
export interface Action {
  label: string;
  detailLabel?: string;
  invoke: () => void;
  glyph?: string;
  pressed?: boolean;
  description?: string;
  emphasis?: "primary" | "secondary";
  currentStep?: boolean;
  expanded?: boolean;
  disabled?: boolean;
}
export interface Entry extends Partial<Terrain> {
  title: string;
  speaker?: Speaker;
  inline?: { id: string; content: ReactNode };
  collectionHeading?: CollectionHeading;
  failure?: MeliFailure;
  detail?: string;
  action?: () => void;
  kind?: "utterance" | "answer" | "section" | "group" | "divider";
  inset?: number;
  anchor?: string;
  scrollAnchor?: string;
  diagram?: Diagram;
  calendar?: MonthGrid;
  periodGrid?: PeriodGrid;
  choices?: WorkChoices;
  controls?: WorkControls;
  dividerAfter?: boolean;
  gapBefore?: number;
  compact?: boolean;
}
export interface LayoutVersion {
  id: string;
  label: string;
  detail?: string;
  selected: boolean;
  select: () => void;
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
  hiveToolbar?: HiveToolbar;
  emptyHive?: { start?: () => void };
  hiveMap?: { items: Terrain[]; open: (id: string) => void };
  hiveList?: {
    count: number;
    entry: (index: number) => Entry | undefined;
    reveal: (from: number, to: number, signal: AbortSignal) => Promise<void>;
  };
  receipt?: SegmentLinks & { anchor: string; leftScroll?: boolean; passive?: boolean; thread?: string; submission?: string;
    continuations?: ReadonlyMap<string, { previous?: string; next?: string }>;
  };
  deck?: ChoiceDeck;
  actionMenu?: Action[];
  feedbackActions?: Action[];
  feedbackHeading?: CollectionHeading;
  layoutVersions?: LayoutVersion[];
  /** Number of feedback actions plus the disclosure, even while temporarily unavailable. */
  feedbackSlots?: number;
  appearance?: { night: boolean; toggle: () => void };
  actions?: Action[];
  secondaryActions?: Action[];
  menu?: Action[];
  journeyRail?: ViewRail;
  message?: MeliMessage;
  ask?: (text: string) => void;
  command?: {
    label: string;
    purpose?: "filter" | "field";
    context?: string;
    initialValue?: string;
    inputType?: "multiline" | "datetime-local";
    required?: boolean;
    options?: string[];
    placeholder?: string;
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
  viewNotifications?: (failure?: MeliFailure) => void;
  reportNotice?: (failure: MeliFailure) => void;
  context?: string;
  voice?: Action;
}
type Rect = { x: number; y: number; w: number; h: number };
type HitAction = Action & {
  hiveGroup?: number;
  identity?: string;
  currentPage?: boolean;
  movingChoice?: boolean;
  reveal?: () => void;
  hiddenTarget?: boolean;
  inContent?: boolean;
  controlGroup?: {key:string; label:string; radio?: boolean};
};
type Hit = HitAction &
  Rect & {
    hiveGroup?: number;
    firstCell?: { clipPath: string; caption: Rect };
  };
function segmentKeys(event: ReactKeyboardEvent<HTMLDivElement>) {
  if (event.altKey || event.ctrlKey || event.metaKey) return;
  const radios = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="radio"]'));
  const index = radios.indexOf(event.target as HTMLButtonElement);
  if (index < 0) return;
  const last = radios.length - 1;
  const next = {
    ArrowRight: (index + 1) % radios.length,
    ArrowDown: (index + 1) % radios.length,
    ArrowLeft: (index + last) % radios.length,
    ArrowUp: (index + last) % radios.length,
    Home: 0,
    End: last,
  }[event.key];
  if (next === undefined) return;
  event.preventDefault();
  radios[next]!.focus({ preventScroll: true });
  radios[next]!.click();
}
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
  theme: "M20 15a8 8 0 0 1-11-11 8.5 8.5 0 1 0 11 11Z",
  bell: "M4 17l2-3v-4a6 6 0 0 1 12 0v4l2 3ZM10 20h4",
  send: "M12 20V4M5 11l7-7 7 7",
  next: "M9 5l7 7-7 7",
  menu: "M4 7h16M4 12h11M4 17h7",
  mic: "M9 6a3 3 0 0 1 6 0v6a3 3 0 0 1-6 0ZM5 11a7 7 0 0 0 14 0M12 18v4",
};
export function Canvas({ view }: { view: CanvasView }) {
  const [history, setHistory] = useState<{ owner: string; start: number } | null>(null);
  const trail = view.deck?.trail;
  const owner = JSON.stringify([view.key, trail?.authorityKey, trail?.groups[trail.active]?.id ?? view.deck?.sourceKey]);
  const versions = view.layoutVersions;
  const available = !!versions?.length && view.feedbackActions?.some(a => !a.disabled) && !view.command;
  const historyOpen = available && history?.owner === owner;
  useLayoutEffect(() => {
    if (history && !historyOpen) setHistory(null);
  }, [history, historyOpen]);
  const notice = view.message instanceof MeliFailure ? view.message : undefined;
  const report = view.reportNotice;
  useEffect(() => {
    if (notice && report) report(notice);
  }, [notice, report]);
  const guidance = typeof view.message === "string" ? view.message : undefined;
  const blocker = report ? undefined : notice;
  const entries = view.entries?.some((entry) => entry.failure)
    ? view.entries.flatMap((entry) => {
        const failure = entry.failure;
        return failure && view.viewNotifications
          ? [
              entry,
              {
                title: "View error in Notifications",
                action: () => view.viewNotifications?.(failure),
                compact: true,
              },
            ]
          : [entry];
      })
    : view.entries;
  const context = view.trail && view.trail !== view.heading && view.trail !== view.subtitle
    ? view.trail : undefined;
  const subtitle = [context, view.subtitle].filter(Boolean).join(" · ");
  let display: DisplayView = { ...view, trail: undefined,
    entries: blocker?.errorId ? [{ title: "Error ID " + blocker.errorId }, ...(entries ?? [])] : entries,
    message: guidance, subtitle: blocker?.message || (!view.ask && guidance) || subtitle,
    draftHint: guidance || view.draftHint };
  if (historyOpen && versions) {
    const close = () => setHistory(null);
    display = {
      ...display,
      closeLayoutHistory: close,
      entries: [], receipt: undefined, feedbackActions: [], feedbackSlots: 0,
      deck: {
        noun: "Layout history", trail, sourceKey: owner + "/history",
        choices: {
          layout: "stack", items: versions.map(version => ({
            id: version.id, title: version.label, detail: version.detail,
            selected: version.selected, action: () => {
              if (!version.selected) version.select();
              close();
            },
          })),
        },
        controls: [{ label: "Close history", invoke: close }],
        start: history.start, selectStart: start => setHistory({ owner, start }),
      },
    };
  } else if (versions) {
    display = {
      ...display,
      feedbackSlots: view.feedbackSlots ? view.feedbackSlots + 1 : undefined,
      feedbackActions: view.feedbackActions?.length ? [...view.feedbackActions, {
        label: "Layout history", glyph: "history", disabled: !available || versions.length < 2,
        invoke: () => setHistory({ owner, start: Math.max(0, versions.findIndex(v => v.selected)) }),
      }] : view.feedbackActions,
    };
  }
  return display.receipt?.continuations?.size
    ? <ReceiptSegments key={view.key} view={display} />
    : <CanvasSurface view={display} />;
}

type DisplayView = Omit<CanvasView, "message"> & { message?: string; closeLayoutHistory?: () => void };
interface ReceiptSegment {
  key: string;
  rail: RailStops;
  conversation?: SegmentLinks;
}

// The outer rail keeps every result and review. Only the active receipt segment
// is mounted in the reading viewport, including its own native editors.
function ReceiptSegments({view}: {view: DisplayView}) {
  const receipt = view.receipt!;
  const groups = useMemo(() => {
    const all = view.entries ?? [];
    return all.flatMap((row, i) => row.anchor ? [{ key: row.anchor, label: row.title, i }] : []);
  }, [view.entries]);
  const [selection, select] = useState(() => ({ requested: receipt.anchor,
    key: view.position?.receipt?.group ?? receipt.anchor }));
  const following = useRef(true);
  let key = selection.key;
  if (receipt.anchor !== selection.requested) {
    if (!receipt.passive || (key === selection.requested && following.current)) key = receipt.anchor;
    select({ requested: receipt.anchor, key });
  }
  const active = Math.max(0,groups.findIndex(g => g.key === key));
  const group = groups[active];
  if (!group) return <CanvasSurface view={view} />;
  function open(key: string) {
    if (groups.some(g => g.key === key)) select({ requested: receipt.anchor, key });
  }
  const links = receipt.continuations!.get(group.key);
  const end = groups[active+1]?.i ?? view.entries!.length;
  const entries = view.entries!.slice(group.i + (links ? 1 : 0), end);
  if (entries.at(-1)?.kind === "divider") entries.pop();
  return <CanvasSurface view={{...view, entries}} segment={{
    key: group.key, conversation: links ? {
      previous: links.previous ? () => open(links.previous!) : receipt.previous,
      next: links.next ? () => open(links.next!) : receipt.next,
    } : undefined,
    rail: { active, count: groups.length, at: i => ({ key: groups[i]!.key,
      conversation: receipt.continuations?.has(groups[i]!.key) ? receipt.thread : undefined,
      description: groups[i]!.label, open: () => open(groups[i]!.key) }) },
  }} following={following} />;
}

function InlineEntry({
  entry,
  offset,
  measure,
}: {
  entry: NonNullable<Entry["inline"]>;
  offset: number;
  measure: (id: string, height: number) => void;
}) {
  const element = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const node = element.current!;
    const update = () =>
      measure(entry.id, Math.ceil(node.getBoundingClientRect().height));
    update();
    const observer = new ResizeObserver(update);
    observer.observe(node);
    return () => observer.disconnect();
  }, [entry.id, measure]);
  return (
    <div ref={element} className="receipt-inline" style={{ top: offset }}>
      {entry.content}
    </div>
  );
}

interface ReadingArea {
  key: string; box: Rect; track: Rect; offset: number; max: number; submission?: string;
  collection?: string;
  // The persisted item anchor changes only when crossing a fitted window.
  anchor?: number;
  anchorAt?: (offset: number) => number;
  selectAnchor?: (anchor: number) => void;
}
function CanvasSurface({
  view, segment, following,
}: {
  view: DisplayView;
  segment?: ReceiptSegment;
  following?: { current: boolean };
}) {
  const surface = useRef<HTMLDivElement>(null),
    canvas = useRef<HTMLCanvasElement>(null),
    engine = useRef<ReturnType<typeof graphics> | null>(null),
    texture = useRef<HTMLCanvasElement | null>(null),
    input = useRef<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>(null);
  const { w, h, dpr, zoomed } = useSize();
  const small = w < 720,
    margin = small ? 19 : Math.max(45, Math.min(90, w * 0.07));
  const [gpu, setGpu] = useState(0),
    [failure, setFailure] = useState(""),
    [controls, showControls] = useState<Hit[]>([]);
  const savedAppearance = useAppearance();
  const night = view.appearance?.night ?? savedAppearance.night;
  const [draft, setDraft] = useState(() => view.position?.draft ?? view.draftSeed ?? ""),
    [scroll, setScroll] = useState(0),
    [introScroll, setIntroScroll] = useState(0),
    [offset, setOffset] = useState(0),
    [menu, setMenu] = useState(false),
    [actionsOpen, setActionsOpen] = useState(false),
    [focused, focus] = useState("");
  useLayoutEffect(() => {
    setDraft(view.position?.draft ?? view.draftSeed ?? "");
  }, [view.key, view.draftSeed, view.position]);
  function write(value: string) {
    if (view.position) view.position.draft = value;
    setDraft(value);
  }
  const terrain = useMemo<Terrain[]>(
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
  // The Hive shares the content turn but has its own depth slider and gestures.
  const routeRail = view.journeyRail?.showStops ? view.journeyRail : undefined;
  const railRight = w - (small ? 6 : 12);
  const railCenter = Math.min(h - 32, h / 2 + (short ? 11 : small ? 23 : 42));
  const choiceReceipt = !!view.receipt && (view.receipt.leftScroll === true || !!view.entries?.some(row => row.choices));
  const readerInset = segment?.conversation || choiceReceipt ? scrollInset(margin) : 0;
  const documentWidth = Math.max(1, Math.min(950, w - 2 * margin,
    routeRail || view.receipt ? railRight - 56 - margin : Infinity) - readerInset);
  const bodyEdge = short ? 62 : small ? 68 : 76;
  // A landscape keyboard can leave less than a height of two ordinary rows.
  // Share the heading line with the horizontal shelf before fitting any cards.
  // Short landscape has room for the actions beside the title. This leaves
  // vertical space for a section caption and its complete touch target.
  const inlineDeckShelf = !!(view.deck || routeRail) && (h < 355 || (w >= 520 && h < 420));
  const shelfX = inlineDeckShelf ? margin + Math.min(300, Math.max(86, w * .33)) + 12 : margin;
  const overviewHeadingY = bodyEdge + (short ? 14 : small ? 18 : 25);
  const overviewSubtitleY = overviewHeadingY + (short ? 25 : small ? 32 : 43);
  const overviewActionGap = short ? 23 : small ? 29 : 35;
  const overviewSectionGap = short ? 12 : small ? 17 : 23;
  const depth = view.hiveDepth;
  const hiveShell = !!view.hive || !!view.hiveToolbar;
  const hasHive = !!view.hive && terrain.length > 0;
  const railBesideHeading = w >= 900 || (short && w >= 600);
  const railWidth = Math.min(
    w - margin * 2,
    40 + 55 * ((depth?.stops.length ?? 1) - 1),
  );
  const depthBox: Plot | null =
    hiveShell && depth && depth.stops.length > 1
      ? {
          x: railBesideHeading || view.hiveToolbar ? w - margin - railWidth : margin,
          y: railBesideHeading
            ? overviewHeadingY - 7
            : overviewSubtitleY + (short ? 12 : 16),
          w: railWidth,
          h: 44,
        }
      : null;
  const [stripOffset, scrollStrip] = useState(0);
  const [bodyStripY, setBodyStripY] = useState(0);
  const [feedbackOpen, setFeedbackOpen] = useState(false);
  const feedbackId = useId();
  const feedbackAvailable = !!view.feedbackActions?.length;
  const feedbackSlots = view.feedbackSlots ?? (feedbackAvailable ? view.feedbackActions!.length + 1 : 0);
  const documentCaption = !view.deck && (!!view.feedbackHeading || feedbackSlots > 0);
  const feedbackOwner = view.deck?.trail?.groups[view.deck.trail.active]?.id;
  useLayoutEffect(() => {
    setFeedbackOpen(false);
  }, [view.key, feedbackOwner, feedbackAvailable]);
  const stripY = Math.max(
    overviewSubtitleY + overviewActionGap,
    depthBox ? depthBox.y + depthBox.h + (short ? 10 : 16) : 0,
  );
  const measureStrip = useRef<CanvasRenderingContext2D | null>(null);
  const strip = useMemo(() => {
    const actions = [...(view.actions ?? [])];
    if (view.actionMenu?.length)
      actions.push({ label: "Actions", expanded: actionsOpen, invoke: () => setActionsOpen(open => !open) });
    const utilities = view.hiveToolbar?.utilities ?? [
      ...(view.hiveHome && !hiveShell ? [view.hiveHome] : []),
      ...(view.secondaryActions ?? []),
    ];
    if (!view.hiveToolbar && !utilities.length && !actions.length) return null;
    const ctx = measureStrip.current ??= document.createElement("canvas").getContext("2d");
    if (!ctx) return null;
    ctx.font = "550 12px Inter, system-ui, sans-serif";
    return stripLayout(w - margin - shelfX, shelfX, stripY, actions, utilities,
      label => ctx.measureText(label).width, !!view.hiveToolbar);
  }, [w, margin, shelfX, stripY, view.actions, view.actionMenu, view.hiveToolbar, view.hiveHome, view.secondaryActions, hiveShell, actionsOpen]);
  const stripPosition = Math.min(stripOffset, strip?.limit ?? 0);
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
  const scrollList = useRef<((delta: number) => void) | null>(null);
  const readingId = useId();
  const [reading, setReading] = useState<ReadingArea>();
  const activeReading = useRef<ReadingArea | undefined>(undefined);
  const localReading = useRef(new Map<string, {offset: number; max: number; submission?: string; anchor?: number}>());
  const readings = view.position ? (view.position.readings ??= new Map()) : localReading.current;
  function moveReading(to: number) {
    const r = activeReading.current;
    if (!r) return;
    const offset = Math.round(Math.max(0, Math.min(r.max, to)));
    if (offset === r.offset) return;
    if (r.collection && !r.anchorAt) {
      moveDocument(introLimit.current + offset);
      return;
    }
    const anchor = r.anchorAt?.(offset);
    readings.set(r.key, {offset, max:r.max, submission:r.submission, anchor});
    activeReading.current = {...r,offset,anchor};
    setReading(activeReading.current);
    if (anchor !== undefined && anchor !== r.anchor) r.selectAnchor?.(anchor);
  }
  const moveReadingNow = useRef(moveReading);
  moveReadingNow.current = moveReading;
  const [workWindow, setWorkWindow] = useState<WorkWindow | null>(null);
  const [listPreview, setListPreview] = useState<number | null>(null);
  const [listFocused, setListFocused] = useState(false);
  const [listAttempt, retryList] = useState(0);
  const [failedWindow, setFailedWindow] = useState<WorkWindow | null>(null);
  const reveal = view.hiveList?.reveal;
  useEffect(() => {
    if (!workWindow || workWindow.key !== view.key || !reveal) return;
    const ctrl = new AbortController();
    setFailedWindow(null);
    void reveal(workWindow.from, workWindow.to, ctrl.signal).catch(() => {
      if (!ctrl.signal.aborted) setFailedWindow(workWindow);
    });
    return () => ctrl.abort();
  }, [reveal, workWindow, listAttempt, view.key]);
  const listBounds = useRef<Plot | null>(null);
  function overList(clientX: number, clientY: number) {
    const list = listBounds.current;
    if (!list || !surface.current) return false;
    const rect = surface.current.getBoundingClientRect();
    const x = clientX - rect.left,
      y = clientY - rect.top;
    return (
      x >= list.x && x < list.x + list.w && y >= list.y && y < list.y + list.h
    );
  }
  const listWheel = useRef({ at: -Infinity, distance: 0, turned: false });
  function showHiveRow(index: number) {
    if (view.position) view.position.hiveRow = index;
    setOffset(index);
  }
  const command = view.command,
    field = command?.purpose === "field" ? command : undefined,
    commandKey = command && JSON.stringify([view.key, command.id, command.purpose, command.label, command.context]),
    hasComposer = !!(view.ask || command);
  const [entry, setEntry] = useState<{ key: string; value: string }>();
  const annotation = entry && entry.key === commandKey ? entry.value : command?.initialValue ?? "";
  const opener = useRef<{ key: string; label: string } | null>(null);
  useLayoutEffect(() => {
    setEntry(undefined);
    if (command) {
      const active = document.activeElement;
      const label = active?.closest("button")?.getAttribute("aria-label");
      if (field && label) opener.current = { key: view.key, label };
      const node = input.current;
      node?.focus({ preventScroll: true });
      if (field && (node instanceof HTMLTextAreaElement || node instanceof HTMLInputElement && node.type === "text")) node.select();
    } else if (opener.current) {
      const prior = opener.current;
      opener.current = null;
      if (prior.key === view.key)
        Array.from(surface.current?.querySelectorAll("button") ?? [])
          .find(button => button.getAttribute("aria-label") === prior.label)?.focus({ preventScroll: true });
    }
  }, [commandKey]);
  const inlineViewport = useRef<HTMLDivElement>(null);
  const [inlineHeights, setInlineHeights] = useState<
    ReadonlyMap<string, number>
  >(new Map());
  const measureInline = useCallback((id: string, height: number) => {
    setInlineHeights((previous) =>
      previous.get(id) === height
        ? previous
        : new Map(previous).set(id, height),
    );
  }, []);
  const choiceLayouts = useMemo(() => {
    const layouts = new Map<WorkChoices, ChoicesLayout>();
    if (!view.entries?.some(entry => entry.choices)) return layouts;
    const ctx = document.createElement("canvas").getContext("2d");
    if (!ctx) return layouts;
    const width = documentWidth;
    for (const entry of view.entries)
      if (entry.choices) layouts.set(entry.choices, layoutChoices(ctx, entry, width, wrapped));
    return layouts;
  }, [view.entries, documentWidth]);
  const controlLayouts = useMemo(() => {
    const layouts = new Map<WorkControls, WorkControlsLayout>();
    if (!view.entries?.some((entry) => entry.controls)) return layouts;
    const ctx = document.createElement("canvas").getContext("2d");
    if (!ctx) return layouts;
    const width = documentWidth;
    for (const entry of view.entries)
      if (entry.controls)
        layouts.set(
          entry.controls,
          layoutWorkControls(ctx, entry.controls, width),
        );
    return layouts;
  }, [view.entries, documentWidth]);
  const lastRailScope = useRef("");
  const focusMarker = useRef<string | null>(null);
  const status = useRef<HTMLDivElement>(null);
  const submittedCommand = useRef(false);
  const progressId = view.deck?.progress?.id;
  const conversationGroup = view.deck?.conversation ? feedbackOwner ?? view.key : undefined;
  useLayoutEffect(() => {
    if (submittedCommand.current && (progressId || conversationGroup) && !command) {
      // Dismiss the composer keyboard when the conversation or revision arrives.
      // Only intentional keyboard navigation transfers focus to a rail dot.
      focusMarker.current = null;
      focus("");
      status.current?.focus({ preventScroll: true });
    }
    submittedCommand.current = false;
  }, [progressId, conversationGroup, command?.id]);
  useLayoutEffect(() => {
    if (!surface.current) return;
    const current = surface.current.querySelector<HTMLButtonElement>(
      "[data-deck-marker][aria-current=page]",
    );
    if (current && (routeRail?.takeFocus(current.dataset.deckMarker ?? "") || current.dataset.deckMarker === focusMarker.current)) {
      focusMarker.current = null;
      current.focus({ preventScroll: true });
    }
  }, [controls]);
  const historyFocusOwner = useRef<string | undefined>(undefined);
  useLayoutEffect(() => {
    const owner = JSON.stringify([view.key, view.deck?.trail?.authorityKey, feedbackOwner]);
    if (view.closeLayoutHistory) {
      if (historyFocusOwner.current === owner || !controls.some(a => a.label === "Close history")) return;
      const rows = surface.current?.querySelectorAll<HTMLButtonElement>("[data-deck-choice]");
      if (!rows?.length) return;
      const current = Array.from(rows).find(row => row.getAttribute("aria-pressed") === "true");
      (current ?? rows[0]!).focus({ preventScroll: true });
      historyFocusOwner.current = owner;
    } else if (historyFocusOwner.current) {
      if (historyFocusOwner.current !== owner || !feedbackAvailable) {
        historyFocusOwner.current = undefined;
        return;
      }
      const options = surface.current?.querySelector<HTMLButtonElement>("[data-feedback-disclosure]");
      if (options) {
        historyFocusOwner.current = undefined;
        options.focus({ preventScroll: true });
      }
    }
  }, [controls, view.closeLayoutHistory, view.key, view.deck?.trail?.authorityKey, feedbackOwner, feedbackAvailable]);
  const [deckMeasures] = useState(() => new DeckMeasureCache());
  const sectionRevision = useRef({ data: view.deck?.sections, id: 0 });
  const deckLayout = useRef<{
    deck: ChoiceDeck;
    signature: string;
    value: ReturnType<typeof layoutChoiceDeck>;
  } | null>(null);
  const deckNavigation = useRef<{
    middle: Rect;
    rail: RailStops;
    document?: boolean;
  } | null>(null);
  const reportedPages = useRef<{
    key: string;
    listener: ChoiceDeck["onPages"];
  } | null>(null);
  const [deckAnnouncement, setDeckAnnouncement] = useState("");
  const [deckReading, setDeckReading] = useState("");
  const deckDataset = useMemo(() => {
    const deck = view.deck;
    if (!deck) return undefined;
    if (deck.sections !== sectionRevision.current.data) {
      sectionRevision.current = { data: deck.sections, id: sectionRevision.current.id + 1 };
    }
    const { items, ...layout } = deck.choices;
    return JSON.stringify([
      view.key,
      deck.noun,
      deck.sourceKey,
      // Proposal status and messages can update in the first frame. The
      // segment remains the same destination while its footer is measured.
      deck.conversation ? undefined : deck.notice ?? deck.description,
      deck.limit,
      deck.origin,
      sectionRevision.current.id,
      !!deck.conversation,
      layout,
      items.map((i) => [i.id, i.title, i.detail, i.group, i.selected, i.exclusiveGroup, i.icon]),
    ]);
  }, [view.deck, view.key]);
  const deckRevision = useRef({
    dataset: undefined as string | undefined,
    revision: 0,
  });
  function insideDeck(x: number, y: number) {
    const r = deckNavigation.current?.middle;
    return !!r && x >= r.x && x < r.x + r.w && y >= r.y && y < r.y + r.h;
  }
  function clearRailFocusForPointer() {
    setListFocused(false);
    const active = document.activeElement;
    if (active instanceof HTMLButtonElement && active.hasAttribute("data-deck-marker") && surface.current?.contains(active)) {
      active.blur();
    }
  }
  function jumpDeck(index: number, keepFocus = false) {
    const rail = deckNavigation.current?.rail;
    if (!rail || index < 0 || index >= rail.count || index === rail.active) return;
    const stop = rail.at(index);
    if (keepFocus) {
      focusMarker.current = "deck-page/" + stop.key;
      routeRail?.focusOnArrival(focusMarker.current);
    }
    stop.open();
  }
  const receiptIndex = useMemo(() => {
    if (!view.receipt) return null;
    const ctx = document.createElement("canvas").getContext("2d");
    if (ctx)
      ctx.font = (small ? "15" : "16") + "px Inter, system-ui, sans-serif";
    return receiptLayout(
      view.entries ?? [],
      small,
      ctx
        ? (s, row) => row.speaker
          ? paragraphLines(ctx, s, Math.max(1, Math.min(640, documentWidth - 8))).map(line => line.text)
          : wrapped(ctx, s, documentWidth - 32)
        : undefined,
      (entry) => {
        const height = entry.controls
          ? controlLayouts.get(entry.controls)?.height
          : entry.choices
            ? choiceLayouts.get(entry.choices)?.height
            : entry.diagram
              ? diagramGeometry(
                  documentWidth,
                  entry.diagram.branches.length,
                ).height + 8
              : undefined;
        return height === undefined
          ? undefined
          : height + (entry.gapBefore ?? 0);
      },
      inlineHeights,
    );
  }, [
    view.entries,
    !!view.receipt,
    w,
    small,
    margin,
    choiceLayouts,
    controlLayouts,
    inlineHeights,
  ]);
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
    reportedPages.current = null;
    const saved = view.position?.receipt;
    setScroll(saved?.key === view.key && (!segment || saved.group === segment.key) ? saved.offset : 0);
    setIntroScroll(saved?.key === view.key ? saved.intro : 0);
    setOffset(view.hive ? (view.position?.hiveRow ?? 0) : 0);
    setListPreview(null);
    setListFocused(false);
    scrollStrip(0);
    swipe.current = null;
    setMenu(false);
    setOverFirstCell(false);
  }, [view.key, segment?.key]);
  const boxW = Math.min(w - margin * 2, 620),
    boxX = (w - boxW) / 2,
    boxY = h - 62;
  const chipLabel = field?.context ?? command?.label ?? "";
  const chipW = command
    ? Math.min(boxW * 0.42, Math.max(63, chipLabel.length * 8 + 23))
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
      if (!command.busy) {
        submittedCommand.current = true;
        command.submit(field ? annotation : annotation.trim());
      }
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
      tint = night ? "#292934" : "#edeef5",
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
    let inBody = false;
    let chromeOffset = 0,
      chromeClip = 0;
    function hit(
      a: HitAction,
      x: number,
      y: number,
      bw: number,
      bh: number,
    ) {
      const start = Math.max(chromeClip, y - chromeOffset),
        end = y - chromeOffset + bh;
      if (end <= start) return;
      hits.push({ ...a, inContent: inBody, x, y: start, w: bw, h: end - start });
      if (focused === (a.identity ?? a.label)) {
        c.strokeStyle = accent;
        c.lineWidth = 2;
        if (a.controlGroup?.key === "visual-feedback" || a.identity === "feedback-options") {
          c.beginPath();
          c.arc(x + bw / 2, y + bh / 2, 16, 0, Math.PI * 2);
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
    icon(
      {
        label: night ? "Light appearance" : "Dark appearance",
        glyph: "theme",
        invoke: view.appearance?.toggle ?? (() => setAppearance(night ? "light" : "dark")),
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
    const headerScroll = hiveShell || view.deck || routeRail || documentCaption ? 0 : introScroll;
    c.save();
    c.beginPath();
    c.rect(0, bodyEdge, w, Math.max(1, h - bodyEdge));
    c.clip();
    c.translate(0, -headerScroll);
    chromeOffset = headerScroll;
    chromeClip = bodyEdge;
    const headingWidth =
      inlineDeckShelf && strip ? shelfX - margin - 12 : depthBox && railBesideHeading ? depthBox.x - margin - 24 : w - margin * 2;
    let headingSize = short ? 24 : small ? 31 : 46;
    font(headingSize, 530);
    if (hiveShell && !view.wrapHeading) {
      const width = c.measureText(view.heading).width;
      if (width > headingWidth) {
        headingSize = Math.max(
          20,
          Math.floor((headingSize * headingWidth) / width),
        );
      }
    }
    font(headingSize, 530);
    function headerLines(value: string, width: number, limit: number) {
      const lines = wrapped(c, value, width);
      if (lines.length <= limit) return lines;
      return [...lines.slice(0, limit - 1), lines[limit - 1]!.trimEnd() + "…"];
    }
    const wrapTitle = !inlineDeckShelf && (view.wrapHeading || (!!routeRail && !hiveShell && h >= 400));
    const headingLines = wrapTitle ? headerLines(view.heading, headingWidth, h >= 630 ? 3 : 2) : [view.heading];
    const headingStep = headingSize + 4;
    const extraHeadingHeight = (headingLines.length - 1) * headingStep;
    const headingY = overviewHeadingY;
    const subtitleY = overviewSubtitleY + (inlineDeckShelf ? 11 : 0) + extraHeadingHeight;
    headingLines.forEach((line, i) => {
      text(
        line,
        margin,
        headingY + i * headingStep,
        headingSize,
        fg,
        530,
        headingWidth,
      );
    });
    const subtitleWidth = inlineDeckShelf ? w - 2 * margin : headingWidth;
    const subtitleSize = small ? 13 : 15;
    font(subtitleSize, 450);
    const subtitleLines = !view.subtitle ? [] :
      routeRail && !hiveShell && !inlineDeckShelf && h >= 400
        ? headerLines(view.subtitle, subtitleWidth, 2) : [view.subtitle];
    const subtitleStep = subtitleSize + 4;
    subtitleLines.forEach((line, i) =>
      text(line, margin, subtitleY + i * subtitleStep, subtitleSize, muted, 450, subtitleWidth));
    if (depth && depthBox) {
      drawHiveDepth(c, depthBox, depth, depthPreview, depthFocused, {
        fg,
        muted,
        line,
        paper: night ? "#100f10" : "#f6f3ed",
        accent: blue,
      });
    }
    const headerBottom = subtitleLines.length ? subtitleY + (subtitleLines.length - 1) * subtitleStep : headingY + extraHeadingHeight;
    let top = headerBottom + overviewActionGap;
    if (depthBox) top = Math.max(top, depthBox.y + depthBox.h + (short ? 10 : 16));
    let actionsAt = { x: margin, y: top };
    if (strip) {
      const drawing = view.hiveToolbar ? strip : {...strip, clip:{...strip.clip, y:inlineDeckShelf ? bodyEdge : top}};
      if (!view.hiveToolbar) setBodyStripY(drawing.clip.y - headerScroll);
      const menuAction = drawing.items.find(item => item.action.expanded !== undefined && item.action.label === "Actions");
      if (menuAction) actionsAt = {
        x:drawing.clip.x + menuAction.x - stripPosition, y:drawing.clip.y + drawing.clip.h - headerScroll,
      };
      c.save();
      if (!view.hiveToolbar) {
        c.beginPath();
        c.rect(0, bodyEdge + headerScroll, w, Math.max(0, h - (hasComposer ? 91 : 44) - bodyEdge));
        c.clip();
      }
      drawActionStrip(c, drawing, stripPosition, view.hiveToolbar?.mode, focused, {
        fg, muted, panel, line, blue, tint,
        edge: night ? "#28252b" : "#e5e0d8",
      });
      c.restore();
      const subtitleClearance = feedbackSlots && w < 400 && h < 355 ? 9 : 25;
      top = inlineDeckShelf ? Math.max(drawing.clip.y + drawing.clip.h + 4,
        view.subtitle ? overviewSubtitleY + subtitleClearance : 0) : drawing.clip.y + drawing.clip.h + overviewSectionGap;
    }
    c.restore();
    // Utility actions scroll with their heading so the next batch can use the
    // whole content area, including on a short landscape screen.
    const introSize = hiveShell || routeRail || documentCaption || segment
      ? 0
      : Math.max(0, top - bodyEdge);
    chromeOffset = 0;
    chromeClip = 0;
    top -= headerScroll;
    let bottom = view.deck && short ? h - (hasComposer ? 67 : 12) : h - (hasComposer ? 91 : 44);
    const statusColors = [
      muted,
      blue,
      amber,
      night ? "#a5c8bf" : "#426e64",
    ] as const;
    const legendTop = top;
    let legendWidth = 0;
    if (view.hive) {
      font(12, 510);
      const legend = drawHiveLegend(
        c,
        margin,
        top,
        w - 2 * margin,
        statusColors,
      );
      legendWidth = legend.width;
      top += legend.height + (short ? 8 : small ? 12 : 16);
    }
    // Measure from the expanded header so the end stays put throughout a swipe.
    function fitScroll(contentHeight: number, lastAnchor = 0) {
      const overflow = Math.max(0, top + headerScroll + contentHeight - bottom);
      const intro = lastAnchor > 0 ? introSize : Math.min(introSize, overflow);
      introLimit.current = intro;
      maxScroll.current = Math.max(0, overflow - intro, lastAnchor);
      if (introScroll > intro) setIntroScroll(intro);
    }
    inBody = true;
    let bodyLeft = margin;
    function documentHit(
      action: HitAction,
      x: number,
      y: number,
      width: number,
      height: number,
    ) {
      const start = Math.max(top, y),
        end = Math.min(bottom, y + height);
      const target = {
        ...action,
        reveal: () => {
          const delta =
            y < top
              ? y - top
              : Math.min(y - top, Math.max(0, y + height - bottom));
          if (delta && activeReading.current) moveReadingNow.current(activeReading.current.offset + delta);
          else if (delta) moveDocument(scrollPosition.current + delta);
        },
      };
      if (end > start) hit(target, x, start, width, end - start);
      else if (!view.deck)
        hits.push({
          ...target,
          inContent: true,
          hiddenTarget: true,
          x,
          y: top,
          w: 1,
          h: 1,
        });
    }
    function inlineControls(entry: Entry, i: number, y: number) {
      const layout = entry.controls && controlLayouts.get(entry.controls);
      if (!layout || !entry.controls) return 0;
      return paintControls(layout, y, "controls/" + (entry.anchor ?? i), entry.controls.label);
    }
    function paintControls(layout:WorkControlsLayout, y:number, key:string, label = "Work controls", fixed = false) {
      drawWorkControls(c, layout, bodyLeft, y, top, bottom, {
        fg, muted, panel, line, blue, tint,
      });
      const controlGroup = {key, label};
      const addTarget = fixed ? hit : documentHit;
      for (const button of layout.buttons) {
        addTarget(
          {
            ...button.action,
            identity: controlGroup.key + "/" + (button.action.glyph ?? button.action.label),
            controlGroup,
          },
          bodyLeft + button.x,
          y + button.y,
          button.w,
          button.h,
        );
      }
      return layout.height;
    }
    function rowDivider(y: number, width: number, inset = 0) {
      if (y < top || y >= bottom) return;
      c.fillStyle = line;
      c.fillRect(
        bodyLeft + inset + 4,
        Math.round(y),
        Math.max(1, width - inset - 12),
        1,
      );
    }
    const feedbackCount = feedbackAvailable ? (feedbackOpen ? view.feedbackActions!.length + 1 : 1) : 0;
    function paintFeedback(y: number, width: number, wrappedOffset = 0) {
      const actions = view.feedbackActions;
      if (!actions?.length) return;
      const disclosure: Action = {
        label: "Layout feedback options", glyph: "more", expanded: feedbackOpen,
        invoke: () => setFeedbackOpen(open => !open),
      };
      const buttons = feedbackButtons(feedbackOpen ? [...actions, disclosure] : [disclosure], bodyLeft, y, width, wrappedOffset);
      const options = buttons.pop()!;
      // Keep the disclosure in place and first in the tab order. The actions
      // follow in reading order and only exist while expanded.
      for (const { action, x, y: at, w, h } of [options, ...buttons]) {
        const toggle = action === disclosure;
        const start = Math.max(top, at), end = Math.min(bottom, at + h);
        if (end <= start) continue;
        drawFeedbackGlyph(c, action.glyph ?? "", x + w / 2, at + h / 2,
          action.disabled ? muted : (action.pressed || (toggle && feedbackOpen)) ? blue : fg,
          action.pressed);
        // Header controls stay in place when a receipt scrolls or a keyboard user focuses them.
        hit({
          ...action,
          controlGroup: toggle ? undefined : { key: "visual-feedback", label: "View feedback" },
          identity: toggle ? "feedback-options" : "visual-feedback/" + action.label,
        }, x, start, w, end - start);
      }
    }
    function diagramEntry(diagram: Diagram, y: number, column: number) {
      const height = diagramGeometry(column, diagram.branches.length).height;
      if (y + height <= top || y >= bottom) return height;
      const targets: Hit[] = [];
      c.save();
      c.translate(bodyLeft, y);
      drawDiagram(c, diagram, column, { fg, muted, line, panel, accent }, (branch, x, dy, w, h) => {
        targets.push({
          label: branch.label + " · " + branchCount(diagram, branch), invoke: branch.open,
          x: bodyLeft + x, y: y + dy, w, h,
        });
      });
      c.restore();
      for (const target of targets) {
        const start = Math.max(target.y, top), end = Math.min(target.y + target.h, bottom);
        if (end > start) hit(target, target.x, start, target.w, end - start);
      }
      return height;
    }
    function choices(entry: Entry, index: number, y: number) {
      const layout = entry.choices && choiceLayouts.get(entry.choices);
      if (!layout) return 0;
      drawChoices(c, layout, bodyLeft, y, top, bottom, {
        fg, muted, panel, line, accent: blue, tint: night ? "#292934" : "#edeef5",
      });
      for (const card of layout.cards) {
        if (!card.item.action) continue;
        const at = y + card.y;
        documentHit({
          label: card.item.title, invoke: card.item.action, pressed: card.item.selected,
          identity: "choice/" + (entry.anchor ?? index) + "/" + card.item.id,
          controlGroup: card.segment ? { key: "options/" + index + "/" + card.item.exclusiveGroup,
            label: card.item.exclusiveGroup!, radio: true } : undefined,
          description: [card.item.group, card.item.detail].filter(Boolean).join(". ") || undefined,
        }, bodyLeft + card.x, at, card.w, card.h);
      }
      return layout.height;
    }
    let deckFrame: DeckFrame | undefined;
    const segmentRail = segment && (routeRail?.bind(segment.rail, view.heading) ?? segment.rail);
    let documentStops = singleStop(view.heading);
    const markerHits = (rail: RailStops, indicator: RailGeometry) => {
      if (indicator.step <= 0 || menu || actionsOpen) return;
      const group = { key: "deck-pages", label: "Page navigation" };
      for (let rel = -indicator.neighbors; rel <= indicator.neighbors; rel++) {
        const page = rail.active + rel;
        if (page < 0 || page >= rail.count) continue;
        const stop = rail.at(page);
        hit({
          label: (rel === 0 ? "Current group " : "Go to group ") + (page + 1) + " of " + rail.count,
          description: stop.description, identity: "deck-page/" + stop.key,
          currentPage: rel === 0, controlGroup: group, invoke: stop.open,
        }, indicator.x - 22, indicator.y + rel * indicator.step - 22, 44, 44);
      }
    };
    let reader: ReadingArea | undefined;
    function bindReader(key: string, box: Rect, contentHeight: number, submission?: string) {
      const max = Math.max(0, Math.ceil(contentHeight - box.h));
      const saved = readings.get(key);
      const atEnd = !saved || saved.max - saved.offset <= 16;
      const submitted = !!submission && !!saved && saved.submission !== submission;
      const offset = Math.min(max, submitted || atEnd && saved?.max !== max ? max : saved?.offset ?? max);
      readings.set(key, {max, offset, submission:submission ?? saved?.submission});
      if (following) following.current = max - offset <= 16;
      const track = leftScrollTrack(box.x, box.y, box.h);
      reader = {key, box, track, offset, max, submission:submission ?? saved?.submission};
      return offset;
    }
    deckNavigation.current = null;
    if (!view.deck) {
      focusMarker.current = null;
      deckLayout.current = null;
      reportedPages.current = null;
    }
    if (deckDataset !== deckRevision.current.dataset) {
      deckRevision.current = {
        dataset: deckDataset,
        revision: deckRevision.current.revision + 1,
      };
    }
    const entries = view.entries ?? [];
    let camera = { centerX: w / 2, centerY: (top + bottom) / 2, scale: 1 };
    let bounds: Plot | null = null;
    let workPage: WorkWindow | null = null;
    scrollList.current = null;
    listBounds.current = null;
    if (documentCaption) {
      const header = feedbackHeader(documentWidth, feedbackSlots);
      if (view.feedbackHeading)
        drawCollectionHeading(c, view.feedbackHeading, margin, top + (feedbackSlots ? 22 : 12),
          feedbackHeader(documentWidth, feedbackCount).captionWidth, { fg, muted });
      paintFeedback(top, documentWidth);
      const headerHeight = Math.max(32, header.height);
      const remaining = bottom - top - headerHeight;
      // Keep a full row reachable even when the phone keyboard reduces the viewport.
      top += headerHeight + Math.min(collectionSectionGap(remaining), Math.max(0, remaining - 44));
    }
    if (view.deck) {
      const deck = view.deck;
      const box = {
        x: margin,
        y: top,
        w: w - 2 * margin,
        h: Math.max(0, bottom - top),
        railRight: w - (small ? 6 : 12),
      };
      const count = feedbackSlots;
      const signature = [box.x, box.y, box.w, box.h, count].join("/");
      if (
        !deckLayout.current ||
        deckLayout.current.deck !== deck ||
        deckLayout.current.signature !== signature
      )
        deckLayout.current = {
          deck,
          signature,
          value: layoutChoiceDeck(c, deck, box, wrapped, count, deckMeasures),
        };
      const {
        layout: fittedChoices, flow,
        middle,
        contentY: centeredY,
        starts,
        active,
        controls: footer,
        controlsY,
        feedbackY, feedbackWrappedOffset,
        right,
        markerX,
        markerY,
        heading, headerY, headingWidth, notice, graph, paragraph, conversationPage,
      } = deckLayout.current.value;
      const scope = deck.trail?.groups[deck.trail.active];
      const layout = flow ?? fittedChoices;
      let contentY = flow ? Math.max(middle.y, Math.min(markerY - flow.height / 2, middle.y + middle.h - flow.height)) : centeredY;
      let visibleHeading = heading;
      if (flow && flow.height > middle.h && !deck.progress) {
        const key = JSON.stringify([view.key, deck.trail?.authorityKey, deck.sourceKey, scope?.id, deck.fitKey, "rows"]);
        const max = Math.ceil(flow.height - middle.h);
        const prior = readings.get(key);
        const anchor = Math.max(0, deck.start);
        const anchorY = anchor > 0 ? flow.cards[anchor]?.y ?? 0 : 0;
        const offset = Math.min(max, prior?.anchor === anchor ? prior.offset : anchorY);
        contentY = middle.y - offset;
        const first = flow.cards.findIndex(card => card.y + card.h > offset);
        const end = flow.cards.findIndex(card => card.y >= offset + middle.h);
        visibleHeading = collectionHeading(heading.label, !!deck.filtered, Math.max(0, first),
          end < 0 ? flow.cards.length : end, flow.cards.length);
        reader = { key, offset, max, anchor, box:middle, collection: deck.noun,
          track:leftScrollTrack(box.x, middle.y, middle.h), selectAnchor:deck.selectStart,
          anchorAt: y => {
            if (y >= max) return starts.at(-1)!;
            const next = starts.findIndex(start => (flow.cards[start]?.y ?? Infinity) > y + 2);
            return starts[next < 0 ? starts.length - 1 : Math.max(0, next - 1)]!;
          },
        };
        readings.set(key, {offset,max,anchor});
      }
      const paged = !flow && starts.length > 1 && !deck.progress;
      if (paged && !menu && !actionsOpen) {
        listBounds.current = { x: box.x, y: middle.y, w: middle.w + middle.x - box.x, h: middle.h };
        scrollList.current = delta => {
          const index = Math.max(0, Math.min(starts.length - 1, active + Math.sign(delta)));
          if (index !== active) deck.selectStart(starts[index]!);
        };
        const track = leftScrollTrack(box.x, middle.y, middle.h);
        if (track.h > 2 * workRailInset)
          drawScrollPosition(c, track, active / (starts.length - 1), starts.length, listFocused, line, accent);
      }
      const railSignature = JSON.stringify([
        view.key,
        deck.trail?.authorityKey,
        deck.trail?.revisionHistoryKey ?? deck.fitKey,
        w,
        h,
        dpr,
      ]);
      if (lastRailScope.current !== railSignature) {
        lastRailScope.current = railSignature;
        focusMarker.current = null;
      }
      const fitted = deckRail(deck);
      const local: RailStops = { ...fitted, at: (i) => {
        const stop = fitted.at(i);
        const page = stop.description;
        const description = routeRail && page && !page.startsWith(view.heading)
          ? view.heading + " · " + page : page;
        return { ...stop, description };
      } };
      const rail = routeRail?.bind(local, view.heading) ?? local;
      const railTop = inlineDeckShelf && strip ? bodyEdge + strip.clip.h : box.y;
      const indicator = middle.h > 0
        ? railGeometry(markerX, routeRail ? railCenter : markerY, routeRail ? bodyEdge : railTop, box.y + box.h, rail.active, rail.count)
        : undefined;
      const pagesKey = JSON.stringify([
        view.key,
        deck.sourceKey,
        deck.fitKey,
        deck.limit,
        deck.origin,
        starts,
        active,
      ]);
      if (
        pagesKey !== reportedPages.current?.key ||
        deck.onPages !== reportedPages.current.listener
      ) {
        reportedPages.current = { key: pagesKey, listener: deck.onPages };
        deck.onPages?.(starts, active);
      }
      setDeckAnnouncement(
        (deck.progress ? [deck.progress.message] : [visibleHeading.announcement, notice?.text])
          .filter(Boolean)
          .join(". "),
      );
      setDeckReading(paragraph?.join("\n") ?? layout.cards.filter(card => !card.item.action)
        .map(card => [card.item.title, card.item.detail].filter(Boolean).join(". ")).join("\n"));
      introLimit.current = maxScroll.current = 0;
      if (introScroll || scroll) moveDocument(0);
      if (!menu && !actionsOpen) {
        if (indicator) {
          deckNavigation.current = paged || !!reader || (conversationPage && conversationPage.height > middle.h)
            ? { middle: {x: box.railRight - 44, y:box.y, w:44, h:box.h}, rail, document:true }
            : { middle: { ...middle, w: box.railRight - box.x }, rail };
        }
        if (middle.h > 0)
          deckFrame = {
            revision: deckRevision.current.revision,
            page: 0,
            box: middle,
            rail: indicator ? { ...indicator, ink: fg } : undefined,
            suspended: !!view.command,
            progress: deck.progress,
            trail:
              scope && deck.trail
                ? {
                    workspace: view.key,
                    group: scope.id,
                    authority: deck.trail.authorityKey,
                    fit: deck.fitKey,
                    turn: deck.trail.transition,
                  }
                : undefined,
          };
      }
      c.save();
      c.beginPath();
      c.rect(box.x, box.y, box.w, box.h);
      c.clip();
      const currentHeading = !deck.progress ? visibleHeading : deck.progressTotal === undefined ? null :
        collectionHeading(heading.label, !!deck.filtered, 0, deck.progressTotal, deck.progressTotal);
      if (currentHeading) drawCollectionHeading(c, currentHeading, box.x, headerY,
        notice?.y === headerY ? headingWidth : feedbackHeader(right, feedbackCount).captionWidth, {fg, muted});
      paintFeedback(feedbackY, right, feedbackWrappedOffset);
      if (!deck.progress && notice)
        notice.lines.forEach((line, i) => text(line, notice.x, notice.y + i * notice.leading, 13, muted, 450, notice.w));
      c.save();
      c.beginPath();
      c.rect(middle.x, middle.y, middle.w, middle.h);
      c.clip();
      drawChoices(
        c,
        layout,
        middle.x,
        contentY,
        middle.y,
        middle.y + middle.h,
        {
          fg,
          muted,
          panel,
          line,
          accent: blue,
          tint: night ? "#292934" : "#edeef5",
        },
      );
      if (flow && reader) {
        paintScrollFade(c, middle, scrollFadeEdges(middle.h, middle.y - contentY,
          contentY + flow.height - middle.y - middle.h));
      }
      if (conversationPage) {
        const offset = bindReader(view.key + "/" + (scope?.id ?? deck.sourceKey ?? "conversation"), middle, conversationPage.height, deck.conversation?.submission);
        const messageY = contentY - offset;
        paintConversation(c, conversationPage, middle.x + conversationPage.inset, messageY,
          {fg, muted, accent:blue}, {top:middle.y, bottom:middle.y + middle.h});
        paintScrollFade(c, middle, scrollFadeEdges(middle.h, middle.y - messageY,
          messageY + conversationPage.height - middle.y - middle.h));
      }
      if (paragraph) {
        c.font = paragraphFont;
        c.fillStyle = fg;
        c.textAlign = "left";
        c.textBaseline = "middle";
        paragraph.forEach((line, i) => c.fillText(line, middle.x + 8, contentY + (i + .5) * paragraphLeading));
      }
      if (graph) {
        c.save();
        c.translate(middle.x, contentY);
        drawDiagram(c, graph.diagram, middle.w, {fg, muted, line, panel, accent}, (branch, x, y, w, h) => {
          const start = Math.max(middle.y, contentY + y), end = Math.min(middle.y + middle.h, contentY + y + h);
          if (end > start) hit({
            label: branch.label + " · " + branchCount(graph.diagram, branch),
            description: [graph.diagram.origin, branch.sample].filter(Boolean).join(". "),
            identity: "deck-branch/" + starts[active] + "/" + branch.label,
            invoke: branch.open, movingChoice: true,
          }, middle.x + x, start, w, end - start);
        }, graph.compact);
        c.restore();
      }
      for (const card of layout.cards) {
        const item = card.item,
          y = contentY + card.y;
        const start = Math.max(middle.y, y),
          end = Math.min(middle.y + middle.h, y + card.h);
        if (item.action && end > start)
          hit(
            {
              label: item.title,
              invoke: item.action,
              pressed: item.selected,
              movingChoice: true,
              description:
                [item.group, item.detail].filter(Boolean).join(". ") ||
                undefined,
              identity: "deck-choice/" + item.id,
              controlGroup: card.segment ? { key: "options/" + item.exclusiveGroup,
                label: item.exclusiveGroup!, radio: true } : undefined,
            },
            middle.x + card.x,
            start,
            card.w,
            end - start,
          );
      }
      c.restore();
      // With the software keyboard open there may be room for only part of
      // the footer. Its native hits must obey the same clip as the painted ink.
      top = middle.y;
      c.save();
      c.beginPath();
      c.rect(box.x, top, box.w, Math.max(0, bottom - top));
      c.clip();
      paintControls(footer, controlsY, "deck-controls");
      c.restore();
      top = box.y;
      c.restore();
      if (indicator) markerHits(rail, indicator);
    } else if (hasHive) {
      const count = view.hiveList?.count ?? entries.length;
      const { list: listPane, model } = hivePanes(
        routeRail ? Math.min(w, railRight - 56 + margin) : w,
        margin,
        top,
        bottom,
        count,
      );
      listBounds.current = listPane;
      const listTop = listPane.y;
      const narrowRows = listPane.w < 226;
      const preferredHeight = narrowRows ? (short ? 68 : 78) : short ? 46 : 60;
      const rowHeight = Math.min(preferredHeight, Math.max(1, listPane.h));
      const paged = count > Math.max(1, Math.floor(listPane.h / rowHeight));
      const footer = paged && listPane.h >= rowHeight + 22 ? 22 : 0;
      const perPage = Math.max(
        1,
        Math.floor((listPane.h - footer) / rowHeight),
      );
      const listInset = paged ? scrollInset(listPane.x) : 0;
      const left = listPane.x + listInset, rowWidth = listPane.w - listInset;
      const lastPage = Math.max(0, Math.ceil(count / perPage) - 1) * perPage;
      const from = Math.min(Math.floor(offset / perPage) * perPage, lastPage);
      const to = Math.min(from + perPage, count);
      if (count && listPane.h >= 1) {
        const railHeight = Math.min(
          listPane.h - footer,
          Math.min(180, Math.max(52, Math.ceil(count / perPage) * 22)),
        );
        const rail = leftScrollTrack(listPane.x, listPane.y, listPane.h - footer, railHeight);
        workPage = { key: view.key, count, perPage, from, to, rail };
        if (paged && railHeight > 2 * workRailInset) {
          drawWorkPosition(c, workPage, listPreview, listFocused, line, accent);
          if (footer)
            text(
              workRangeText(
                Math.min(lastPage / perPage, listPreview ?? from / perPage),
                perPage,
                count,
              ),
              left,
              listPane.y + listPane.h - 11,
              11,
              muted,
              490,
              rowWidth,
            );
        }
      }
      const changePage = (delta: number) => {
        const next = Math.max(
          0,
          Math.min(lastPage, from + Math.sign(delta) * perPage),
        );
        if (next !== from) showHiveRow(next);
      };
      if (paged) scrollList.current = changePage;
      // Where the key fits beside the model, keep that space available to the camera.
      const plotTop =
        margin + legendWidth + 12 <= model.x ? legendTop : model.y;
      const plot = { ...model, y: plotTop, h: Math.max(0, bottom - plotTop) };
      if (plot.h > 5) {
        bounds = plot;
        const insetX = Math.min(36, plot.w * 0.04);
        const insetY = Math.min(24, plot.h * 0.04);
        hiveCamera.mount(
          view.key,
          plot,
          (angle, elevation) =>
            fitHive(
              comb,
              plot.x + insetX,
              plot.y + insetY,
              plot.w - 2 * insetX,
              plot.h - 2 * insetY,
              angle,
              elevation,
            ),
          view.position,
        );
        camera = hiveCamera.camera;
      }
      for (let i = from; i < to; i++) {
        const e = view.hiveList ? view.hiveList.entry(i) : entries[i];
        const y = listTop + (i - from) * rowHeight;
        if (!e) {
          const failed =
            failedWindow?.key === view.key &&
            failedWindow.from === from &&
            failedWindow.to === to;
          text(
            failed ? "Retry loading work" : "Loading work…",
            left,
            y + 15,
            12,
            muted,
            480,
            rowWidth,
          );
          if (failed)
            hit(
              {
                label: "Retry loading work " + (i + 1),
                invoke: () => retryList((n) => n + 1),
              },
              left,
              y,
              rowWidth,
              rowHeight,
            );
          continue;
        }
        drawHiveStatusMark(
          c,
          e.status,
          left + 6,
          y + 16,
          statusColors[e.status ?? -1] ?? muted,
        );
        const titleSize = small ? 14 : 16;
        const detailSize = small ? 11 : 12;
        const inset = narrowRows ? 16 : 22;
        const textWidth = Math.max(1, rowWidth - inset - (narrowRows ? 1 : 24));
        font(titleSize, 540);
        const titleLines = narrowRows
          ? wrapped(c, e.title, textWidth)
          : [e.title];
        const titleLead = titleSize + 2;
        const twoLines = narrowRows && rowHeight >= 58 && titleLines.length > 1;
        text(
          twoLines ? titleLines[0]! : e.title,
          left + inset,
          y + 16,
          titleSize,
          fg,
          540,
          textWidth,
        );
        if (twoLines)
          text(
            titleLines.slice(1).join(" "),
            left + inset,
            y + 16 + titleLead,
            titleSize,
            fg,
            540,
            textWidth,
          );
        if (e.detail) {
          const detailY = y + 16 + (twoLines ? titleLead : 0) + titleLead + 2;
          if (detailY + detailSize / 2 <= y + rowHeight) {
            font(detailSize, 450);
            const detailLines = narrowRows
              ? wrapped(c, e.detail, textWidth)
              : [e.detail];
            const second =
              detailLines.length > 1 &&
              detailY + detailSize * 1.5 + 2 <= y + rowHeight - 3;
            text(
              second ? detailLines[0]! : e.detail,
              left + inset,
              detailY,
              detailSize,
              muted,
              450,
              textWidth,
            );
            if (second)
              text(
                detailLines.slice(1).join(" "),
                left + inset,
                detailY + detailSize + 2,
                detailSize,
                muted,
                450,
                textWidth,
              );
          }
        }
        if (e.action) {
          if (!narrowRows)
            text("›", left + rowWidth - 14, y + rowHeight / 2, 18, muted);
          hit(
            {
              label: e.title + " · " + (e.detail || "Open"),
              invoke: e.action,
              hiveGroup: comb.groups.get(e.group ?? e.key ?? ""),
            },
            left,
            y,
            rowWidth,
            rowHeight,
          );
        }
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
      const transcript = segment?.conversation;
      if (transcript) {
        const messages = entries.filter(row => row.speaker).length;
        drawCollectionHeading(c, {label:"Conversation", detail:messages + (messages === 1 ? " message" : " messages"),
          announcement:"Conversation"}, margin, top + 12, documentWidth, {fg,muted});
        top += 32;
        const navigation = layoutWorkControls(c, {actions:continuationActions({...transcript, ...(segmentRail && conversationNeighbors(segmentRail))})}, documentWidth, small);
        if (navigation.height) {
          paintControls(navigation, bottom - navigation.height, "conversation-links", "Conversation segments", true);
          bottom -= navigation.height;
        }
      }
      if ((transcript || choiceReceipt) && receiptIndex.height > bottom - top) bodyLeft += readerInset;
      const height = Math.max(1, bottom - top),
        column = documentWidth,
        groups = receiptIndex.groups;
      fitScroll(receiptIndex.height, groups.length > 1 ? groups.at(-1)?.y : 0);
      const old = previousReceipt.current;
      const changedView = !old || old.key !== view.key;
      const newAnchor =
        changedView || anchorMemory.current !== view.receipt.anchor;
      const saved = view.position?.receipt;
      const restoration = saved?.key === view.key && (!segment || saved.group === segment.key) && changedView;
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
      const offset = transcript && segment
        ? bindReader(view.key + "/" + segment.key, {x:margin,y:top,w:column + readerInset,h:height}, receiptIndex.height, view.receipt.submission)
        : Math.min(maxScroll.current, Math.max(0, y));
      if (!transcript && choiceReceipt && maxScroll.current > 0) {
        const box = { x: margin, y: top, w: column + readerInset, h: height };
        reader = { key: view.key, box, track: leftScrollTrack(margin, top, height),
          offset, max: maxScroll.current, collection: view.heading };
      }
      previousReceipt.current = { key: view.key, index: receiptIndex };
      anchorMemory.current = view.receipt.anchor;
      if (!transcript && offset !== scroll) setScroll(offset);
      // Browser history tracks the journey step. Saving every wheel tick via
      // replaceState can exhaust the browser's History API rate limit.
      if (view.position)
        view.position.receipt = {
          key: view.key,
          group: segment?.key ?? groups[nearestGroup(groups, offset)]?.key,
          offset,
          intro: restoration
            ? saved.intro
            : Math.min(introScroll, introLimit.current),
        };
      const receiptBox = { x: bodyLeft, y: top, w: column, h: height };
      const fades = scrollFadeEdges(height, offset, receiptIndex.height - offset - height);
      if (inlineViewport.current) {
        Object.assign(inlineViewport.current.style, {
          maskImage: inlineScrollMask(fades),
          top: top + "px",
          left: bodyLeft + "px",
          width: column + "px",
          height: height + "px",
        });
        inlineViewport.current.style.setProperty("--receipt-y", -offset + "px");
      }
      const visible = receiptRange(receiptIndex, offset, height);
      if (visible.from !== visibleRows.from || visible.to !== visibleRows.to)
        showRows(visible);
      c.save();
      c.beginPath();
      c.rect(bodyLeft, top, column, height);
      c.clip();
      const indices = Array.from(
        { length: visible.to - visible.from },
        (_, n) => visible.from + n,
      );
      for (const i of receiptIndex.controlRows)
        if (i < visible.from || i >= visible.to) indices.push(i);
      indices.sort((a, b) => a - b);
      for (const i of indices) {
        const row = entries[i]!,
          y = top + receiptIndex.offsets[i]! - offset;
        const rh =
          (receiptIndex.offsets[i + 1] ?? receiptIndex.height) -
          receiptIndex.offsets[i]!;
        if (row.inline) continue;
        if (row.controls) {
          inlineControls(row, i, y + (row.gapBefore ?? 0));
          continue;
        }
        if (row.dividerAfter) rowDivider(y + rh - 1, column, row.inset);
        if (row.choices) {
          choices(row, i, y + (row.gapBefore ?? 0));
          continue;
        }
        if (row.diagram) {
          diagramEntry(row.diagram, y + (row.gapBefore ?? 0), column);
          continue;
        }
        if (row.kind === "divider") {
          const middle = bodyLeft + column / 2,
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
        if (row.speaker && lines) {
          paintConversationMessage(c, row.speaker, lines, bodyLeft + 4, y + 4, { fg, muted, accent: blue }, false, { top, bottom });
          continue;
        }
        if (lines) {
          const spacing = small ? 20 : 22;
          const start = Math.max(0, Math.floor((top - y - 16) / spacing)),
            end = Math.min(lines.length, Math.ceil((bottom - y) / spacing));
          for (let n = start; n < end; n++)
            text(
              lines[n]!,
              bodyLeft + 4,
              y + 16 + n * spacing,
              small ? 15 : 16,
              fg,
              460,
              column - 16,
            );
          if (row.detail)
            text(
              row.detail,
              bodyLeft + 4,
              y + rh - 14,
              12,
              muted,
              450,
              column - 16,
            );
          continue;
        }
        if (row.collectionHeading) {
          drawCollectionHeading(c, row.collectionHeading, bodyLeft + 4, y + 20, column - 32, { fg, muted });
          continue;
        }
        const section = row.kind === "section";
        text(
          row.title,
          bodyLeft + 4,
          y + (section ? 20 : 17),
          section ? 13 : small ? 15 : 16,
          section ? muted : fg,
          section ? 640 : 520,
          column - 32,
        );
        if (row.detail)
          text(
            row.detail,
            bodyLeft + 4,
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
            text("›", bodyLeft + column - 15, y + rh / 2, 16, muted);
            hit(
              {
                label: row.title + " · " + (row.detail ?? "Open"),
                invoke: row.action,
              },
              bodyLeft,
              minY,
              column,
              maxY - minY,
            );
          }
        }
      }
      paintScrollFade(c, receiptBox, fades);
      c.restore();
      inBody = false;
      if (groups.length) {
        documentStops = {
          count: groups.length, active: nearestGroup(groups, offset + 1),
          at: index => {
            const group = groups[index]!;
            return { key: group.key, description: group.label, open: () => {
              setIntroScroll(index === 0 ? 0 : introLimit.current);
              setScroll(group.y);
            } };
          },
        };
      }
    } else {
      const column = documentWidth;
      let yy = top - scroll;
      c.save();
      c.beginPath();
      c.rect(margin, top, column, Math.max(0, bottom - top));
      c.clip();
      for (const [i, e] of entries.entries()) {
        yy += e.gapBefore ?? 0;
        if (e.collectionHeading) {
          drawCollectionHeading(c, e.collectionHeading, margin + 4, yy + 14, column - 14, { fg, muted });
          yy += 35;
          continue;
        }
        if (e.controls) {
          yy += inlineControls(e, i, yy);
          continue;
        }
        if (e.choices) {
          yy += choices(e, i, yy);
          continue;
        }
        if (e.periodGrid) {
          yy += drawPeriodGrid(
            c,
            e.periodGrid,
            { x: margin, y: yy, w: column, top, bottom },
            { fg, muted, line, panel, accent },
            (a, x, y, w, h) => hit(a, x, y, w, h),
          );
          continue;
        }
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
          yy += diagramEntry(e.diagram, yy, column);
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
        if (e.dividerAfter) rowDivider(yy + height - 1, column, inset);
        yy += height;
      }
      const bodyHeight = Math.max(0, bottom - top);
      paintScrollFade(c, { x: margin, y: top, w: column, h: bodyHeight },
        scrollFadeEdges(bodyHeight, scroll, yy - bottom));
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
    inBody = false;
    if (bounds && cameraTools && !menu && !actionsOpen)
      drawCameraToolbar(c, bounds, panMode, focused, { fg, panel, line });
    if (segment) documentStops = segment.rail;
    if (reader && reader.max > 0 && reader.track.h > 2 * workRailInset && !menu && !actionsOpen)
      drawScrollPosition(c, reader.track, reader.offset / reader.max, 6, listFocused, line, accent);
    if (!view.deck && (routeRail || (!view.journeyRail && documentStops.count > 1))) {
      const rail = segmentRail ?? routeRail?.bind(documentStops, view.heading) ?? documentStops;
      const markerX = railRight - 22, markerY = routeRail ? railCenter : (top + bottom) / 2;
      const box = { x: margin, y: top, w: documentWidth, h: Math.max(1, bottom - top) };
      const indicator = railGeometry(markerX, markerY, routeRail ? bodyEdge : top, bottom, rail.active, rail.count);
      if (!menu && !actionsOpen) {
        if (indicator) {
          markerHits(rail, indicator);
          // A scrollable document turns between views only from the right gutter.
          const scrollable = reader ? reader.max > 0 : !!scrollList.current || !!view.hive || maxScroll.current + introLimit.current > 0;
          deckNavigation.current = {
            middle: scrollable ? { x: railRight - 44, y: top, w: 44, h: box.h }
              : { ...box, w: railRight - margin }, rail, document: scrollable,
          };
        }
        deckFrame = { revision: 0, page: rail.active, box, rail: indicator ? { ...indicator, ink: fg } : undefined };
      }
    }
    if (view.journeyRail) {
      if (!view.journeyRail.showStops && !menu && !actionsOpen) {
        deckFrame = { revision: 0, page: 0, box: {
          x: margin, y: top, w: Math.max(1, w - 2 * margin), h: Math.max(1, bottom - top),
        } };
      }
      if (deckFrame) deckFrame.entry = view.journeyRail.turn;
      const frame = deckFrame;
      view.journeyRail.capture(() => {
        if (!frame || document.hidden || window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) return;
        const { x, y, w: width, h: height } = frame.box;
        if (width <= 0 || height <= 0) return;
        const sheet = document.createElement("canvas");
        sheet.width = buffer.width;
        sheet.height = buffer.height;
        const paint = sheet.getContext("2d");
        if (!paint) return;
        paint.drawImage(buffer, x*density, y*density, width*density, height*density,
          x*density, y*density, width*density, height*density);
        return { image: sheet, box: frame.box, cursor: frame.rail?.active, night };
      });
    }
    if (hasComposer) {
      pill(boxX, boxY, boxW, 45, panel, line);
      if (command) {
        const blueFill = night ? "#233c64" : "#e3edff",
          blueInk = night ? "#c6dcff" : "#154c9a";
        pill(boxX + 7, boxY + 7, chipW, 31, blueFill);
        text(chipLabel, boxX + 18, boxY + 22, 13, blueInk, 660, chipW - 15);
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
        label: field ? "Set value for " + chipLabel : command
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
      const bw = Math.min(252, w - 2 * margin);
      const x = Math.max(margin, Math.min(actionsAt.x, w - margin - bw));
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
        deck:deckFrame,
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
        orbit: !entries.length && !hiveShell && !view.deck,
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
    activeReading.current = menu || actionsOpen ? undefined : reader;
    const newReading = activeReading.current;
    setReading(old => !newReading || !old ? newReading :
      old.key === newReading.key && old.offset === newReading.offset && old.max === newReading.max &&
      old.box.x === newReading.box.x && old.box.y === newReading.box.y && old.box.w === newReading.box.w && old.box.h === newReading.box.h
        ? old : newReading);
    const nextPage = workPage;
    setWorkWindow((old) =>
      old &&
      nextPage &&
      old.key === nextPage.key &&
      old.from === nextPage.from &&
      old.to === nextPage.to &&
      old.count === nextPage.count &&
      old.perPage === nextPage.perPage &&
      old.rail.x === nextPage.rail.x &&
      old.rail.y === nextPage.rail.y &&
      old.rail.w === nextPage.rail.w &&
      old.rail.h === nextPage.rail.h
        ? old
        : nextPage,
    );
    showControls(hits);
  }, [
    view, segment, reading?.offset, deckDataset,
    strip,
    stripPosition,
    choiceLayouts, controlLayouts, feedbackOpen, feedbackSlots, documentCaption,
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
    listPreview,
    listFocused,
    failedWindow,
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
      if (e.ctrlKey || (e.target as Element).closest(".device-error, .hive-action-strip[data-fixed-hive], .hive-view-switch")) return;
      clearRailFocusForPointer();
      if (e.cancelable) e.preventDefault();
      const unit =
        e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? node.clientHeight : 1;
      const delta = e.deltaY * unit;
      const deck = deckNavigation.current;
      const inRail = !!deck && insideDeck(e.clientX, e.clientY);
      const r = activeReading.current;
      if (r && r.max > 0 && !inRail) {
        if ((e.target as Element).closest('[role="scrollbar"]') || (e.clientY >= r.box.y && e.clientY <= r.box.y + r.box.h))
          moveReadingNow.current(r.offset + delta);
        return;
      }
      if (deck && !inRail && !deck.document) return;
      if (deck?.document && !inRail && !scrollList.current) {
        moveDocument(scrollPosition.current + delta);
        return;
      }
      if (scrollList.current || deck) {
        const onMarker = (e.target as Element).closest(
          'input[aria-orientation="vertical"]',
        );
        if (!inRail && !onMarker && !overList(e.clientX, e.clientY)) return;
        if (!delta) return;
        const now = performance.now();
        const gesture = listWheel.current;
        if (
          now - gesture.at > 140 ||
          Math.sign(delta) !== Math.sign(gesture.distance)
        ) {
          gesture.distance = 0;
          gesture.turned = false;
        }
        gesture.at = now;
        gesture.distance += delta;
        if (!gesture.turned && Math.abs(gesture.distance) >= 24) {
          if (deck && inRail) jumpDeck(deck.rail.active + Math.sign(delta));
          else scrollList.current?.(delta);
          gesture.turned = true;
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
          target.closest("input, textarea, select, .device-error, .hive-action-strip[data-fixed-hive], .hive-view-switch"))
      )
        return;
      const rail = deckNavigation.current?.rail;
      if (rail && (!deckNavigation.current?.document || (target instanceof HTMLElement && target.closest("[data-deck-marker]")))) {
        const index = { Home:0, End:rail.count-1,
          ArrowUp:rail.active-1, PageUp:rail.active-1, ArrowDown:rail.active+1, PageDown:rail.active+1 }[e.key];
        if (index !== undefined) {
          e.preventDefault();
          jumpDeck(index, target instanceof HTMLElement && !!target.closest("[data-deck-marker],[data-deck-choice]"));
        }
        return;
      }
      const reader = activeReading.current;
      if (reader && reader.max > 0) {
        const next = {Home:0, End:reader.max, ArrowUp:reader.offset - paragraphLeading,
          ArrowDown:reader.offset + paragraphLeading, PageUp:reader.offset-reader.box.h*.85,
          PageDown:reader.offset+reader.box.h*.85}[e.key];
        if (next !== undefined) {e.preventDefault(); moveReadingNow.current(next);}
        return;
      }
      const fit = deckLayout.current;
      if (fit && scrollList.current && (e.key === "Home" || e.key === "End")) {
        e.preventDefault();
        fit.deck.selectStart(e.key === "Home" ? 0 : fit.value.starts.at(-1)!);
        return;
      }
      if (!scrollList.current && (e.key === "Home" || e.key === "End")) {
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
        if (scrollList.current) scrollList.current(by);
        else moveDocument(scrollPosition.current + by);
      }
    };
    window.addEventListener("keydown", move);
    return () => window.removeEventListener("keydown", move);
  }, [h]);
  const collectionFrame = view.deck && !view.deck.progress && !view.deck.conversation && !menu && !actionsOpen
    ? deckLayout.current?.value : undefined;
  const collectionTrack = collectionFrame && collectionFrame.starts.length > 1
    && !collectionFrame.flow ? leftScrollTrack(margin, collectionFrame.middle.y, collectionFrame.middle.h) : undefined;
  const hitSections: { group?: Hit["controlGroup"]; hits: Hit[] }[] = [];
  for (const action of controls) {
    const last = hitSections.at(-1);
    if (action.controlGroup && last?.group?.key === action.controlGroup.key)
      last.hits.push(action);
    else hitSections.push({ group: action.controlGroup, hits: [action] });
  }
  const renderHit = (a: Hit, i: number, radioTabIndex?: number) => (
    <button
      className={a.firstCell ? "hit first-cell-hit" : "hit"}
      key={a.identity ?? a.label + i}
      data-work-content={a.inContent || undefined}
      data-deck-marker={a.controlGroup?.key === "deck-pages" ? a.identity : undefined}
      data-deck-choice={a.movingChoice || undefined}
      data-visual-action={a.controlGroup?.key === "visual-feedback" || undefined}
      data-feedback-disclosure={a.identity === "feedback-options" || undefined}
      role={a.controlGroup?.radio ? "radio" : undefined}
      tabIndex={a.currentPage === undefined ? radioTabIndex : a.currentPage ? 0 : -1}
      aria-label={a.label}
      aria-current={a.currentPage ? "page" : a.currentStep ? "step" : undefined}
      aria-description={a.description}
      aria-checked={a.controlGroup?.radio ? !!a.pressed : undefined}
      aria-pressed={a.controlGroup?.radio ? undefined : a.pressed}
      aria-expanded={a.expanded}
      aria-controls={a.identity === "feedback-options" && a.expanded ? feedbackId : undefined}
      aria-haspopup={a.expanded === undefined || a.identity === "feedback-options" ? undefined : "menu"}
      style={{ ...rectStyle(a), ...(a.hiddenTarget ? { pointerEvents: "none" } : {}) }}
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
        if (e.currentTarget.matches(":focus-visible")) {
          // Rail focus belongs to its DOM button, outside the turning canvas frame.
          focus(a.currentPage === undefined ? a.identity ?? a.label : "");
          a.reveal?.();
        }
        if (a.hiveGroup) engine.current?.highlightHive(a.hiveGroup);
      }}
      onBlur={() => {
        focus("");
        if (a.hiveGroup) clearHiveHighlight();
      }}
      onClick={(e) => {
        if (e.detail > 0 && a.movingChoice && engine.current?.isDeckTurning?.()) return;
        if (e.detail === 0 && document.activeElement === e.currentTarget && a.controlGroup?.key === "deck-pages" && !a.currentPage && a.identity) {
          focusMarker.current = a.identity;
          routeRail?.focusOnArrival(a.identity);
        }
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
  );
  type Editor = HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement;
  const composerProps = {
    ref: (node: Editor | null) => { input.current = node; },
    autoFocus: view.focusComposer && !view.position?.composerFocused,
    className: "compose",
    "data-command": command?.label,
    "aria-label": field ? chipLabel + " value" : command
      ? command.label + (command.purpose === "filter" ? " filter value" : " feedback note")
      : "Ask the agent",
    "aria-required": field?.required,
    placeholder: command?.placeholder ?? (field ? "Enter value…" : command?.purpose === "filter" ? "Enter value…" : command ? "Add a note…" : undefined),
    autoComplete: "off",
    style: { ...rectStyle(askRect), ...(command ? { color: night ? "#f0ece7" : "#272322" } : {}) },
    value: command ? annotation : draft,
    onFocus: () => {
      focus("");
      if (view.focusComposer && view.position) view.position.composerFocused = true;
    },
    onChange: (event: ChangeEvent<Editor>) => {
      if (commandKey) setEntry({ key: commandKey, value: event.target.value });
      else write(event.target.value);
    },
    onKeyDown: (event: ReactKeyboardEvent<Editor>) => {
      if (command && event.key === "Escape") {
        event.preventDefault();
        if (!command.busy) command.cancel();
      } else if (event.key === "Enter" && !event.nativeEvent.isComposing &&
          !(field?.inputType === "multiline" && event.shiftKey) && !field?.options) {
        event.preventDefault();
        send();
      }
    },
  };
  return (
    <div
      ref={surface}
      className={
        "contour" + (night ? " night" : "") + (zoomed ? " zoomed" : "")
      }
      style={{ height: h }}
      onKeyDown={e => {
        if (view.closeLayoutHistory && e.key === "Escape" && !e.defaultPrevented) {
          e.preventDefault();
          view.closeLayoutHistory();
          return;
        }
        if (feedbackOpen && e.key === "Escape" && !e.defaultPrevented) {
          e.preventDefault();
          setFeedbackOpen(false);
          surface.current?.querySelector<HTMLButtonElement>("[data-feedback-disclosure]")?.focus({ preventScroll: true });
        }
      }}
      // Let the activated hit receive its click before closing the drawer
      // redraws the canvas and replaces the affected hit targets.
      onClick={e => {
        if (feedbackOpen && !(e.target as Element).closest("[data-visual-action], [data-feedback-disclosure], [data-command]"))
          setFeedbackOpen(false);
      }}
      onPointerDownCapture={(e) => {
        clearRailFocusForPointer();
        drag.current = false;
        if (
          !e.isPrimary ||
          e.pointerType === "mouse" ||
          zoomed ||
          (scrollList.current && !insideDeck(e.clientX, e.clientY) && !overList(e.clientX, e.clientY)) ||
          (e.target as Element).closest(
            "input, textarea, select, .device-error, .hive-plot, .hive-action-strip[data-fixed-hive], .hive-view-switch",
          )
        ) {
          swipe.current = null;
          return;
        }
        swipe.current = {
          id: e.pointerId,
          x: e.clientX,
          y: e.clientY,
          origin: activeReading.current?.offset ?? scrollPosition.current,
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
        const r = activeReading.current;
        if (r && r.max > 0 && !insideDeck(start.x,start.y)) {
          if (start.y >= r.box.y && start.y < r.box.y + r.box.h) moveReadingNow.current(start.origin + dy);
          return;
        }
        if (!scrollList.current && (!deckNavigation.current || (deckNavigation.current.document && !insideDeck(start.x, start.y)))) moveDocument(start.origin + dy);
      }}
      onPointerUp={(e) => {
        const start = swipe.current;
        if (start?.id !== e.pointerId) return;
        const dy = start.y - e.clientY;
        if (drag.current && Math.abs(dy) > 25) {
          if (deckNavigation.current && insideDeck(start.x,start.y))
            jumpDeck(deckNavigation.current.rail.active+Math.sign(dy));
          else scrollList.current?.(dy);
        }
        swipe.current = null;
      }}
      onPointerCancel={() => {
        swipe.current = null;
      }}
    >
      <canvas ref={canvas} aria-hidden="true" />
      {reading && reading.max > 0 && reading.track.h > 2 * workRailInset && !failure &&
        <CanvasRange key={reading.key} label={(reading.collection ?? "Conversation") + " position"} controls={readingId}
          box={reading.track} active={reading.offset} max={reading.max} vertical live
          inset={workRailInset} preview={null} setPreview={() => {}} setFocus={setListFocused}
          arrowStep={paragraphLeading} pageStep={Math.max(1, Math.round(reading.box.h*.85))}
          onSelect={moveReading} valueText={i => Math.round(i / reading.max * 100) + "% through " + (reading.collection ?? "conversation")} />}
      {collectionFrame && collectionTrack && collectionTrack.h > 2 * workRailInset && !failure && view.deck &&
        <CanvasRange key={"choices/" + (feedbackOwner ?? view.key)} label={view.deck.noun + " position"} controls={readingId}
          box={collectionTrack} active={collectionFrame.active} max={collectionFrame.starts.length - 1} vertical live
          inset={workRailInset} preview={null} setPreview={() => {}} setFocus={setListFocused}
          onSelect={index => view.deck!.selectStart(collectionFrame.starts[index]!)}
          valueText={index => collectionFrame.pageLabels?.[index] ?? collectionHeading(view.deck!.noun, !!view.deck!.filtered,
            collectionFrame.starts[index]!, collectionFrame.starts[index + 1] ?? view.deck!.choices.items.length,
            view.deck!.choices.items.length).announcement} />}
      {workWindow &&
        workWindow.key === view.key &&
        workWindow.count > workWindow.perPage &&
        workWindow.rail.h > 2 * workRailInset &&
        !failure && (
          <CanvasRange
            key={view.key}
            label="Work list position" controls={readingId}
            box={workWindow.rail}
            active={workWindow.from / workWindow.perPage}
            max={Math.ceil(workWindow.count / workWindow.perPage) - 1}
            inset={workRailInset}
            vertical
            preview={listPreview}
            setPreview={setListPreview}
            setFocus={setListFocused}
            onSelect={(i) => showHiveRow(i * workWindow.perPage)}
            valueText={(i) =>
              workRangeText(i, workWindow.perPage, workWindow.count)
            }
          />
        )}
      {strip && !failure && !menu && !actionsOpen && (
        <HiveActionStrip
          layout={view.hiveToolbar ? strip : {...strip, clip:{...strip.clip, y:bodyStripY}}}
          toolbar={view.hiveToolbar}
          viewport={view.hiveToolbar ? undefined : {top:bodyEdge, bottom:h-(hasComposer ? 91 : 44)}}
          revealRow={() => {
            if (bodyStripY < bodyEdge) moveDocument(introScroll + bodyStripY - bodyEdge);
            else moveDocument(scrollPosition.current + Math.max(0, bodyStripY + strip.clip.h - (h - (hasComposer ? 91 : 44))));
          }}
          offset={stripPosition}
          scroll={scrollStrip}
          focus={focus}
        />
      )}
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
          plot={plotBounds}
          camera={hiveCamera}
          pan={panMode}
          toolsVisible={cameraTools && !menu && !actionsOpen}
          showTools={setCameraTools}
          focusTool={focus}
          togglePan={() => setPanMode((v) => !v)}
          clear={clearHiveHighlight}
          pick={(point) => {
            const cell = cellAt(point);
            engine.current?.highlightHive(cell?.groupIndex ?? 0);
            return !!cell;
          }}
          open={(point) => {
            const cell = cellAt(point);
            if (!cell) return false;
            if (view.hiveMap) view.hiveMap.open(cell.memberId);
            else view.entries?.[cell.bucket]?.action?.();
            return true;
          }}
        />
      )}
      {!failure && (
        <>
          <div ref={status} className="sr" role="status" aria-live="polite" tabIndex={-1}>
            {view.heading}. {view.subtitle}. {view.deck ? deckAnnouncement : view.feedbackHeading?.announcement}. {view.message}
          </div>
          <div className="sr">
            <h1>{view.heading}</h1>
            {view.deck?.conversation && (
              <section id={readingId} aria-label="Conversation">
                {conversationMessages(view.deck.conversation).map((message, i) =>
                  <div key={i}><h2>{message.speaker}</h2><p>{message.text}</p></div>)}
              </section>
            )}
            {!view.hive && <p>{view.trail}</p>}
            {view.hive && (
              <ul aria-label="Work status legend">
                {hiveStatusLabels.map((label) => (
                  <li key={label}>{label}</li>
                ))}
              </ul>
            )}
            <div id={view.deck?.conversation ? undefined : readingId} role={segment?.conversation ? "region" : undefined}
              aria-label={segment?.conversation ? "Conversation" : undefined}>
            {view.deck && !view.deck.conversation && <p>{[deckAnnouncement, deckReading].filter(Boolean).join(". ")}</p>}
            {(view.hive && workWindow?.key === view.key
              ? Array.from(
                  { length: workWindow.to - workWindow.from },
                  (_, i) => {
                    const index = workWindow.from + i;
                    return view.hiveList
                      ? view.hiveList.entry(index)
                      : view.entries?.[index];
                  },
                ).filter((row): row is Entry => !!row)
              : view.receipt && !segment?.conversation
                ? view.entries?.slice(visibleRows.from, visibleRows.to)
                : view.entries
            )?.map((e, i) => e.speaker ? (
              <section key={i} aria-label={e.speaker}><h2>{e.speaker}</h2><p>{e.title}</p></section>
            ) : (
              <p key={i}>
                {e.title}. {e.detail}
                {e.diagram
                  ? " " +
                    e.diagram.branches
                      .map((b) => b.label + " " + branchCount(e.diagram!, b))
                      .join(", ")
                  : ""}
              </p>
            ))}</div>
          </div>
          {receiptIndex && view.entries?.some((row) => row.inline) && (
            <div
              ref={inlineViewport}
              className="receipt-inline-viewport"
              style={{ visibility: menu || actionsOpen ? "hidden" : undefined }}
              onFocusCapture={(event) => {
                const viewport = event.currentTarget.getBoundingClientRect();
                const target = event.target.getBoundingClientRect();
                const delta =
                  target.top < viewport.top
                    ? target.top - viewport.top - 6
                    : target.bottom > viewport.bottom
                      ? target.bottom - viewport.bottom + 6
                      : 0;
                if (delta) moveDocument(scrollPosition.current + delta);
              }}
              onClickCapture={(event) => {
                if (drag.current && event.detail) {
                  event.preventDefault();
                  event.stopPropagation();
                }
              }}
            >
              {view.entries.map(
                (entry, i) =>
                  entry.inline && (
                    <InlineEntry
                      key={entry.inline.id}
                      entry={entry.inline}
                      offset={receiptIndex.offsets[i]!}
                      measure={measureInline}
                    />
                  ),
              )}
            </div>
          )}
          {hitSections.map((section, i) => section.group ? (
            <div key={section.group.key} id={section.group.key === "visual-feedback" ? feedbackId : undefined} role={section.group.radio ? "radiogroup" : "group"}
              aria-label={section.group.label} onKeyDown={section.group.radio ? segmentKeys : undefined}>
              {section.hits.map((a, index) => renderHit(a, index, section.group?.radio
                ? (index === Math.max(0, section.hits.findIndex((option) => option.pressed)) ? 0 : -1)
                : undefined))}
            </div>
          ) : renderHit(section.hits[0]!, i))}
          {hasComposer && (field?.options ? (
            <select {...composerProps} disabled={field.busy}>
              <option value="">{field.placeholder ?? "Choose…"}</option>
              {field.options.filter(Boolean).map(value => <option value={value} key={value}>{value}</option>)}
            </select>
          ) : field?.inputType === "multiline" ? (
            <textarea {...composerProps} rows={2} readOnly={command?.busy} />
          ) : (
            <input {...composerProps} type={field?.inputType ?? "text"} readOnly={command?.busy}
              maxLength={command && !field ? 1000 : undefined} />
          ))}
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
