import { useLayoutEffect, useRef } from "react";
import type { CSSProperties } from "react";
import type { Action } from "./Canvas";
import type { Plot } from "./hiveCamera";
import { drawPagingArrow, isPagingGlyph } from "./workControls";

export type HiveMode = "hive" | "calendar";
export interface HiveToolbar {
  mode: HiveMode;
  setMode: (mode: HiveMode) => void;
  utilities: Action[];
}
interface StripAction {
  action: Action;
  x: number;
  width: number;
  utility: boolean;
}
export function stripLayout(
  width: number,
  x: number,
  y: number,
  actions: Action[],
  tools: Action[],
  measure: (text: string) => number,
  withViewSwitch = true,
) {
  const toggleW = withViewSwitch ? (width < 520 ? 119 : 143) : 0;
  const toggle: Plot = { x: x + width - toggleW, y, w: toggleW, h: 42 };
  const clip: Plot = {
    x,
    y,
    w: Math.max(
      1,
      withViewSwitch ? width - toggleW - (width < 520 ? 10 : 20) : width,
    ),
    h: toggle.h,
  };
  const items: StripAction[] = [];
  let end = 0;
  function append(action: Action, utility: boolean) {
    const w = isPagingGlyph(action.glyph)
      ? 44
      : Math.ceil(measure(action.label)) + 24;
    items.push({ action, x: end, width: w, utility });
    end += w + 7;
  }
  actions.forEach((a) => append(a, false));
  const divider = actions.length && tools.length ? end + 5 : null;
  if (divider !== null) end += 18;
  tools.forEach((a) => append(a, true));
  if (!withViewSwitch) clip.w = Math.min(clip.w, Math.max(1, end - 7));
  return { clip, toggle, items, divider, limit: Math.max(0, end - 7 - clip.w) };
}
export type StripLayout = ReturnType<typeof stripLayout>;
const modeNames = ["Hive", "Calendar"] as const;
const modes = ["hive", "calendar"] as const;
function segments(toggle: Plot) {
  const first = Math.round(toggle.w * 0.4);
  return [
    { ...toggle, w: first },
    { ...toggle, x: toggle.x + first, w: toggle.w - first },
  ];
}
type StripInk = {
  fg: string;
  muted: string;
  line: string;
  panel: string;
  blue: string;
  tint: string;
  edge?: string;
};
export function drawActionStrip(
  c: CanvasRenderingContext2D,
  layout: StripLayout,
  offset: number,
  mode: HiveMode | undefined,
  focus: string,
  ink: StripInk,
) {
  const { clip, toggle, items, divider, limit } = layout;
  function pill(
    x: number,
    y: number,
    w: number,
    h: number,
    fill: string,
    stroke: string,
    focused = false,
  ) {
    c.beginPath();
    c.roundRect(x + 0.5, y + 0.5, w - 1, h - 1, h / 2);
    c.fillStyle = fill;
    c.fill();
    c.lineWidth = focused ? 2.5 : 1;
    c.strokeStyle = stroke;
    c.stroke();
  }
  c.save();
  c.beginPath();
  c.rect(clip.x, clip.y, clip.w, clip.h);
  c.clip();
  c.textAlign = "center";
  c.textBaseline = "middle";
  c.font = "550 12px Inter, system-ui, sans-serif";
  const center = clip.y + clip.h / 2;
  for (const { action, x, width, utility } of items) {
    const left = clip.x + x - offset;
    if (left + width <= clip.x || left >= clip.x + clip.w) continue;
    pill(
      left,
      center - 15,
      width,
      30,
      utility ? ink.tint : ink.panel,
      focus === action.label ? ink.blue : ink.line,
      focus === action.label,
    );
    const color = action.disabled ? ink.muted : utility ? ink.blue : ink.fg;
    if (isPagingGlyph(action.glyph)) {
      drawPagingArrow(c, action.glyph, left + width / 2, center, color);
    } else {
      c.fillStyle = color;
      c.fillText(action.label, left + width / 2, center, width - 14);
    }
  }
  if (divider !== null) {
    c.beginPath();
    c.arc(clip.x + divider - offset, center, 2, 0, 2 * Math.PI);
    c.fillStyle = ink.muted;
    c.fill();
  }
  // Tint the outer edge even when it lands in the gap between two pills.
  // The cue vanishes at the actual ends of the row.
  const fade = (left: number, reverse: boolean) => {
    const mask = c.createLinearGradient(left, 0, left + 14, 0);
    mask.addColorStop(0, reverse ? "transparent" : (ink.edge ?? ink.panel));
    mask.addColorStop(1, reverse ? (ink.edge ?? ink.panel) : "transparent");
    c.fillStyle = mask;
    c.fillRect(left, center - 14, 14, 28);
  };
  if (offset > 0.5) fade(clip.x, false);
  if (offset + 0.5 < limit) fade(clip.x + clip.w - 14, true);
  c.restore();
  if (!mode) return;
  c.save();
  c.textAlign = "center";
  c.textBaseline = "middle";
  pill(toggle.x, center - 16, toggle.w, 32, ink.panel, ink.line);
  segments(toggle).forEach((part, i) => {
    const active = modes[i] === mode;
    if (active || focus === modeNames[i] + " view")
      pill(
        part.x + 2,
        center - 14,
        part.w - 4,
        28,
        active ? ink.tint : ink.panel,
        ink.blue,
        focus === modeNames[i] + " view",
      );
    c.font = (active ? "650" : "510") + " 12px Inter, system-ui, sans-serif";
    c.fillStyle = active ? ink.blue : ink.muted;
    c.fillText(modeNames[i]!, part.x + part.w / 2, center);
  });
  c.restore();
}
const boxStyle = (box: Plot): CSSProperties => ({
  position: "absolute",
  left: box.x,
  top: box.y,
  width: box.w,
  height: box.h,
});
export function HiveActionStrip({
  layout,
  toolbar,
  offset,
  scroll,
  focus,
  viewport,
  revealRow,
}: {
  layout: StripLayout;
  toolbar?: HiveToolbar;
  viewport?: { top: number; bottom: number };
  revealRow?: () => void;
  offset: number;
  scroll: (offset: number) => void;
  focus: (label: string) => void;
}) {
  const area = useRef<HTMLDivElement>(null);
  const current = useRef(offset);
  current.current = offset;
  const pointer = useRef<{
    id: number;
    x: number;
    y: number;
    start: number;
    moved: boolean;
  } | null>(null);
  const suppressClick = useRef(false);
  const { clip, limit, items } = layout;
  const y = viewport ? Math.max(viewport.top, clip.y) : clip.y;
  const visible = {
    ...clip,
    y,
    h: Math.max(0, Math.min(clip.y + clip.h, viewport?.bottom ?? Infinity) - y),
  };
  function move(value: number) {
    current.current = Math.max(0, Math.min(limit, value));
    scroll(current.current);
  }
  useLayoutEffect(() => {
    const node = area.current!;
    function wheel(e: WheelEvent) {
      if (e.ctrlKey || (!toolbar && !limit)) return;
      e.preventDefault();
      e.stopPropagation();
      const scale = e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? clip.w : 1;
      move(
        current.current +
          (Math.abs(e.deltaX) > Math.abs(e.deltaY) ? e.deltaX : e.deltaY) *
            scale,
      );
    }
    node.addEventListener("wheel", wheel, { passive: false });
    return () => node.removeEventListener("wheel", wheel);
  }, [limit, clip.w, scroll, !!toolbar]);
  function reveal(item: StripAction) {
    const left = item.x - (item.x ? 14 : 0);
    const right = item.x + item.width + 14 - clip.w;
    if (item.width >= clip.w || left < current.current) move(left);
    else if (right > current.current) move(right);
  }
  const buttons = (utility: boolean) =>
    items.map((item, i) =>
      item.utility !== utility ? null : (
        <button
          key={item.action.label + i}
          className="hit"
          data-strip-index={i}
          aria-label={item.action.label}
          disabled={item.action.disabled}
          aria-expanded={item.action.expanded}
          aria-haspopup={
            item.action.expanded === undefined ? undefined : "menu"
          }
          title={item.action.label}
          style={boxStyle({
            x: item.x - offset,
            y: 0,
            w: item.width,
            h: visible.h,
          })}
          onFocus={(e) => {
            if (e.currentTarget.matches(":focus-visible")) {
              if (visible.h < clip.h) revealRow?.();
              reveal(item);
              focus(item.action.label);
            }
          }}
          onBlur={() => focus("")}
          onClick={() => item.action.invoke()}
        >
          {item.action.label}
        </button>
      ),
    );
  return (
    <>
      <div
        className="hive-action-strip"
        ref={area}
        data-fixed-hive={toolbar ? true : undefined}
        role="toolbar"
        aria-label="Work actions"
        style={{ ...boxStyle(visible), overflow: "clip", touchAction: "none" }}
        onPointerDown={(e) => {
          if (!e.isPrimary || e.button !== 0) return;
          pointer.current = {
            id: e.pointerId,
            x: e.clientX,
            y: e.clientY,
            start: offset,
            moved: false,
          };
          suppressClick.current = false;
        }}
        onPointerMove={(e) => {
          const p = pointer.current;
          if (!p || p.id !== e.pointerId) return;
          const dx = e.clientX - p.x,
            dy = e.clientY - p.y;
          if (
            !toolbar &&
            !p.moved &&
            Math.abs(dy) > Math.max(8, Math.abs(dx))
          ) {
            pointer.current = null;
            suppressClick.current = true;
            return;
          }
          if (!limit) return;
          if (!p.moved) {
            if (Math.abs(dx) <= Math.max(5, Math.abs(e.clientY - p.y))) return;
            p.moved = true;
            suppressClick.current = true;
            e.currentTarget.setPointerCapture(e.pointerId);
          }
          move(p.start - dx);
          e.stopPropagation();
        }}
        onPointerUp={() => {
          pointer.current = null;
        }}
        onPointerCancel={() => {
          pointer.current = null;
        }}
        onLostPointerCapture={(e) => {
          if (e.target === e.currentTarget) pointer.current = null;
        }}
        onClickCapture={(e) => {
          if (suppressClick.current && e.detail !== 0) {
            e.preventDefault();
            e.stopPropagation();
          }
          suppressClick.current = false;
        }}
        onKeyDown={(e) => {
          if (e.ctrlKey || e.metaKey || e.altKey) return;
          const reachable = Array.from(
            e.currentTarget.querySelectorAll<HTMLButtonElement>(
              "button:enabled",
            ),
          );
          const i = reachable.indexOf(e.target as HTMLButtonElement);
          const next = {
            ArrowLeft: i - 1,
            ArrowRight: i + 1,
            Home: 0,
            End: reachable.length - 1,
          }[e.key];
          if (next === undefined) return;
          e.preventDefault();
          e.stopPropagation();
          const dest =
            reachable[Math.min(reachable.length - 1, Math.max(next, 0))];
          if (dest) {
            const item = items[Number(dest.dataset.stripIndex)]!;
            reveal(item);
            dest.focus({ preventScroll: true });
            focus(item.action.label);
          }
        }}
      >
        <div
          role="group"
          aria-label={toolbar ? "Period actions" : "Content actions"}
        >
          {buttons(false)}
        </div>
        <div
          role="group"
          aria-label={toolbar ? "Workspace tools" : "Workspace navigation"}
        >
          {buttons(true)}
        </div>
      </div>
      {toolbar && (
        <div
          className="hive-view-switch"
          role="group"
          aria-label="Workspace view"
          onKeyDown={(e) => {
            if (e.altKey || e.ctrlKey || e.metaKey) return;
            const index = { ArrowLeft: 0, Home: 0, ArrowRight: 1, End: 1 }[
              e.key
            ];
            if (index === undefined) return;
            e.preventDefault();
            e.stopPropagation();
            e.currentTarget
              .querySelectorAll("button")
              [index]?.focus({ preventScroll: true });
            if (toolbar.mode !== modes[index]) toolbar.setMode(modes[index]!);
          }}
        >
          {segments(layout.toggle).map((part, i) => (
            <button
              key={modes[i]}
              className="hit"
              aria-label={modeNames[i] + " view"}
              aria-pressed={toolbar.mode === modes[i]}
              style={boxStyle(part)}
              onClick={() => {
                if (toolbar.mode !== modes[i]) toolbar.setMode(modes[i]!);
              }}
              onFocus={(e) => {
                if (e.currentTarget.matches(":focus-visible"))
                  focus(modeNames[i] + " view");
              }}
              onBlur={() => focus("")}
            >
              {modeNames[i]}
            </button>
          ))}
        </div>
      )}
    </>
  );
}
