import type { Action } from "./Canvas";
import type { Plot } from "./hiveCamera";
import { layoutWorkControls, type WorkControlsLayout } from "./workControls";

const hitSize = 44;
export const feedbackGlyphPaths: Record<string, string> = {
  like: "M12 20.5 3.9 12.6C.3 8.8 2.7 3.5 7.2 3.5c2.1 0 3.7 1.1 4.8 2.8 1.1-1.7 2.7-2.8 4.8-2.8 4.5 0 6.9 5.3 3.3 9.1Z",
  dislike:
    "M19 3.5h2.5v9H19z M16.5 12.5l-4.2 7.3c-.7 1.2-2.4.8-2.7-.4-.3-1.5.5-4.2 1-5.9H5.4c-1.6 0-2.5-1.2-2.1-2.7l1.3-5.1c.4-1.3 1.4-2.2 2.9-2.2h5.6l3.4 1.2Z",
  history: "M3 5v5h5 M3.3 10a9 9 0 1 1 1.1 6.4 M12 7v5l3 2",
  bookmark: "M6 3.5h12v17l-6-4-6 4Z",
  regenerate: "M20 9a8 8 0 1 0-.7 7 M20 3.7V9h-5.3",
};

export interface FeedbackFooterLayout extends WorkControlsLayout {
  pill?: Plot;
  options: Plot[];
  scrollable?: boolean;
}

// Keep complete controls alongside the expanding pill whenever that gives the
// shortest footer. If a long label needs the whole line, put the controls below.
export function layoutFeedbackFooter(
  c: CanvasRenderingContext2D, actions: Action[], width: number, slots: number,
  compact = width < 700, singleRow = false,
): FeedbackFooterLayout {
  const full = layoutWorkControls(c, { actions }, width, compact);
  if (!slots) return { ...full, options: [] };

  const cell = Math.min(hitSize, width);
  const maxColumns = Math.max(1, Math.min(slots, Math.floor(width / hitSize)));
  const gap = compact ? 6 : 10;
  const top = 3, bottom = 6;
  const longest = Math.max(0, ...full.buttons.map(button => button.w));
  let columns = maxColumns;
  let pillHeight = Math.ceil(slots / columns) * hitSize;
  let layout = full, x = 0, y = actions.length ? pillHeight + 2 : 0;
  let height = y + (actions.length ? full.height : top + pillHeight + bottom);

  // At equal height prefer side-by-side groups and fewer wraps of the normal
  // controls, so the commit pair can travel across the row together.
  for (let cols = maxColumns; actions.length && cols >= 1; cols--) {
    const offset = cols * cell + gap;
    const remaining = width - offset;
    if (remaining < longest) continue;
    const ordinary = layoutWorkControls(c, { actions }, remaining, compact, true);
    const groupHeight = Math.ceil(slots / cols) * hitSize;
    const required = Math.max(top + groupHeight + bottom, ordinary.height);
    if (required > height || (required === height && !y && ordinary.height >= layout.height)) continue;
    columns = cols;
    pillHeight = groupHeight;
    height = required;
    layout = ordinary;
    x = offset;
    y = 0;
  }
  let pillWidth = columns * cell;
  let scrollable = false;
  if (singleRow && slots > 1 && height > top + hitSize + bottom) {
    // With the keyboard open, leave the disclosure and the commit pair
    // fixed while the reader swipes or tabs through the remaining options.
    const controlsWidth = Math.max(0, ...full.buttons.map(b => b.x + b.w));
    const available = width - controlsWidth - (actions.length ? gap : 0);
    if (available >= 2 * cell && full.buttons.every(b => b.y === top)) {
      columns = slots;
      pillWidth = Math.min(available, slots * cell);
      pillHeight = hitSize;
      height = top + pillHeight + bottom;
      scrollable = pillWidth < slots * cell;
      layout = full;
      x = pillWidth + gap;
      y = 0;
    }
  }
  const options = Array.from({ length: slots }, (_, i) => ({
    x: (i % columns) * cell, y: top + Math.floor(i / columns) * hitSize, w: cell, h: hitSize,
  }));
  return {
    options, height, scrollable, pill: { x: 0, y: top, w: pillWidth, h: pillHeight },
    buttons: layout.buttons.map(b => ({ ...b, x: b.x + x, y: b.y + y })),
    dividers: layout.dividers.map(d => ({ x: d.x + x, y: d.y + y })),
  };
}
