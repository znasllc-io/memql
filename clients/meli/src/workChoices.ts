import { drawChoiceIcon, drawSegment, exclusiveGroupEnd, measureSegments, type ChoiceIcon, type Segment } from "./segmentedChoices";
import type { Entry } from "./Canvas";
import type { Layout } from "./scene";

export interface WorkChoice {
  id: string;
  title: string;
  detail?: string;
  action?: () => void;
  selected?: boolean;
  group?: string;
  exclusiveGroup?: string;
  icon?: ChoiceIcon;
}
export interface WorkChoices extends Pick<Layout, "selectionIndicator" | "choiceIcons"> {
  layout: "stack" | "grid" | "segmented";
  density?: "comfortable" | "compact";
  spacing?: "normal" | "wide";
  dividers?: "none" | "line";
  items: WorkChoice[];
}
type Box = { x: number; y: number; w: number; h: number };
export type PlacedChoice = Box & {
  segment?: Segment;
  leadingIcon?: ChoiceIcon;
  marker?: "circle" | "check" | "chevron";
  textWidth: number;
  item: WorkChoice;
  title: string[];
  detail: string[];
};
type Caption = { lines: string[]; y: number; size: number; subtitle?: boolean };
export interface ChoicesLayout {
  width: number;
  height: number;
  cards: PlacedChoice[];
  captions: Caption[];
  separators: { x: number; y: number; w: number }[];
  inset: number;
  grid: boolean;
  inlineGroups?: boolean;
}

const titleFont = "570 16px Inter, system-ui, sans-serif";
const detailFont = "450 13px Inter, system-ui, sans-serif";
const leadingIconSpace = 26;
const captionFont = (size: number) =>
  "580 " + size + "px Inter, system-ui, sans-serif";

export function layoutChoices(
  c: CanvasRenderingContext2D,
  entry: Entry,
  width: number,
  wrap: (c: CanvasRenderingContext2D, text: string, width: number) => string[],
  frame?: { columns: number; concise?: boolean; inlineGroups?: boolean; availableHeight?: number },
): ChoicesLayout {
  const choices = entry.choices!;
  const compact = choices.density === "compact";
  const grid = choices.layout === "grid";
  const wide = choices.spacing === "wide";
  const gap =
    (frame ? (compact ? 6 : 10) : compact ? 10 : 16) + (wide ? 12 : 0);
  const outer = frame
    ? width
    : Math.max(
        1,
        Math.min(
          width,
          grid
            ? Math.min(
                990,
                Math.max(1, choices.items.length) * (330 + gap) - gap,
              )
            : 620,
        ),
      );
  const columns = frame
    ? grid
      ? frame.columns
      : 1
    : grid
      ? Math.min(
          3,
          choices.items.length || 1,
          Math.max(1, Math.floor((outer + 16) / 244)),
        )
      : 1;
  const cardW = choices.layout === "segmented" ? Math.min(outer, 420) : (outer - (columns - 1) * gap) / columns;
  const inset = frame
    ? cardW < 160
      ? 8
      : 12
    : grid
      ? compact
        ? 13
        : 17
      : 12;
  const cards: PlacedChoice[] = [],
    captions: Caption[] = [];
  const sectionStarts: number[] = [];
  let y = 2;
  function linesFor(value: string, available: number, maxLines: number) {
    const lines = wrap(c, value, available);
    if (!frame || lines.length <= maxLines) return lines;
    if (maxLines === 0) return [];
    const shown = lines.slice(0, maxLines);
    let last = shown[maxLines - 1]!;
    while (last && c.measureText(last + "…").width > available)
      last = Array.from(last).slice(0, -1).join("");
    shown[maxLines - 1] = last.trimEnd() + "…";
    return shown;
  }
  function caption(value: string, size: number, subtitle = false) {
    c.font = subtitle ? detailFont : captionFont(size);
    const lines = linesFor(value, Math.max(1, outer - 10), frame?.concise ? 1 : Infinity);
    captions.push({ lines, y, size, subtitle });
    y += lines.length * (size + 6) + (frame ? 1 : 6);
  }
  c.save();
  if (entry.title) caption(entry.title, 15);
  if (entry.detail) caption(entry.detail, 13, true);
  if (entry.title || entry.detail) y += frame ? 2 : compact ? 4 : 10;
  let run: PlacedChoice[] = [];
  function finishRow() {
    if (!run.length) return;
    const height = Math.max(...run.map((card) => card.h));
    for (const card of run) {
      card.h = height;
      cards.push(card);
    }
    y += height + (grid ? gap : (compact ? 3 : 8) + (wide ? 12 : 0));
    run = [];
  }
  let previousGroup: string | undefined;
  let segmentEnd = 0;
  for (let index = 0; index < choices.items.length; index++) {
    const item = choices.items[index]!;
    if (item.group !== previousGroup) {
      finishRow();
      if (item.group && !frame?.inlineGroups) {
        if (cards.length) {
          y += wide ? 28 : 16;
          sectionStarts.push(y);
        }
        caption(item.group, 13);
      }
      previousGroup = item.group;
    }
    const previous = choices.items[index - 1];
    if (choices.layout === "segmented" && item.exclusiveGroup &&
      (previous?.exclusiveGroup !== item.exclusiveGroup || previous.group !== item.group)) {
      const end = exclusiveGroupEnd(choices.items, index);
      const block = measureSegments(c, choices.items.slice(index, end), outer, y, wrap, !!frame?.concise, choices.choiceIcons);
      if (block) {
        cards.push(...block.cards);
        if (block.description.length)
          captions.push({ lines: block.description, y: block.captionY, size: 13, subtitle: true });
        y = segmentEnd = block.end;
        index = end - 1;
        continue;
      }
    }
    let marker: PlacedChoice["marker"];
    if (item.selected !== undefined) {
      if (choices.selectionIndicator !== "highlight") marker = choices.selectionIndicator ?? "circle";
    } else if (item.action) marker = "chevron";
    const leadingIcon = choices.choiceIcons === "show" ? item.icon : undefined;
    // Leave the tick's space in every check-only option so a selection never
    // rewraps its neighbors. Highlight-only choices have the entire text column.
    const trailing = marker ? (frame ? 26 : 36) : 0;
    const available = Math.max(1, cardW - 2 * inset - trailing - (leadingIcon ? leadingIconSpace : 0));
    c.font = titleFont;
    const title = linesFor(item.title, available, frame?.concise ? 1 : Infinity);
    c.font = detailFont;
    const detail = item.detail
      ? linesFor(item.detail, available, frame?.concise ? 0 : Infinity)
      : [];
    const vpad = frame ? (compact ? 5 : 8) : compact ? 10 : 14;
    const height = Math.max(
      frame ? 44 : 46,
      2 * vpad +
        title.length * 21 +
        (detail.length ? 5 + detail.length * 18 : 0),
    );
    run.push({
      item,
      marker,
      leadingIcon,
      textWidth: available,
      x: run.length * (cardW + gap),
      y,
      w: cardW,
      h: height,
      title,
      detail,
    });
    if (run.length === columns) finishRow();
  }
  finishRow();
  c.restore();
  const lastCard = cards.at(-1);
  const lastCaption = captions.at(-1);
  const captionEnd = lastCaption
    ? lastCaption.y + lastCaption.lines.length * (lastCaption.size + 6)
    : 0;
  let height = frame
    ? Math.max(lastCard ? lastCard.y + lastCard.h : 0, captionEnd, segmentEnd) + 2
    : y + 5;
  if (frame?.availableHeight && sectionStarts.length) {
    // Keep the two outside margins as well as a share of the spare height at
    // each section break. Fitting uses natural heights before this expansion.
    const slack = Math.max(0, frame.availableHeight - height);
    const extra = Math.min(wide ? 88 : 64, slack / (sectionStarts.length + 1));
    for (const element of [...cards, ...captions]) {
      const preceding = sectionStarts.filter((start) => start <= element.y).length;
      element.y += extra * preceding;
    }
    height += extra * sectionStarts.length;
  }
  const separators = [];
  if (choices.layout === "stack" && choices.dividers === "line") {
    for (let i = 1; i < cards.length; i++) {
      const previous = cards[i - 1]!,
        next = cards[i]!;
      if (previous.item.group !== next.item.group) continue;
      separators.push({
        x: inset,
        y: (previous.y + previous.h + next.y) / 2,
        w: next.w - 2 * inset,
      });
    }
  }
  return {
    cards,
    captions,
    separators,
    width: outer,
    height,
    grid,
    inlineGroups: frame?.inlineGroups,
    inset,
  };
}

export type ChoiceInk = {
  fg: string;
  muted: string;
  line: string;
  panel: string;
  accent: string;
  tint: string;
};
export function drawChoices(
  c: CanvasRenderingContext2D,
  layout: ChoicesLayout,
  x: number,
  y: number,
  top: number,
  bottom: number,
  ink: ChoiceInk,
) {
  c.save();
  c.textAlign = "left";
  c.textBaseline = "middle";
  for (const caption of layout.captions) {
    c.font = caption.subtitle ? detailFont : captionFont(caption.size);
    c.fillStyle = caption.subtitle || caption.size === 13 ? ink.muted : ink.fg;
    caption.lines.forEach((line, i) => {
      const lineY = y + caption.y + caption.size / 2 + i * (caption.size + 6);
      if (lineY >= top - 8 && lineY < bottom + 8)
        c.fillText(line, x + 3, lineY);
    });
  }
  c.fillStyle = ink.line;
  for (const separator of layout.separators) {
    const at = Math.round(y + separator.y);
    if (at >= top && at < bottom)
      c.fillRect(x + separator.x, at, separator.w, 1);
  }
  for (const card of layout.cards) {
    const left = x + card.x,
      at = y + card.y;
    if (at + card.h <= top || at >= bottom) continue;
    const { item } = card,
      selected = item.selected === true;
    if (card.segment) {
      drawSegment(c, card, left, at, ink);
      continue;
    }
    if (layout.grid || selected) {
      c.beginPath();
      c.roundRect(left + 1, at + 1, card.w - 2, card.h - 2, 12);
      c.fillStyle = selected ? ink.tint : ink.panel;
      c.fill();
      if (layout.grid || !card.marker) {
        c.strokeStyle = selected ? ink.accent : ink.line;
        c.lineWidth = selected && !card.marker ? 2 : 1;
        c.stroke();
      }
    }
    const cy = at + card.h / 2;
    const textLeft = left + layout.inset + (card.leadingIcon ? leadingIconSpace : 0);
    if (card.leadingIcon) {
      c.strokeStyle = selected ? ink.accent : ink.muted;
      drawChoiceIcon(c, card.leadingIcon, left + layout.inset + 9, cy);
    }
    const contentH =
      card.title.length * 21 +
      (card.detail.length ? 5 + card.detail.length * 18 : 0);
    let baseline = at + (card.h - contentH) / 2 + 11;
    if (layout.inlineGroups && item.group) {
      c.font = captionFont(10);
      c.fillStyle = ink.muted;
      c.fillText(
        item.group,
        textLeft,
        at + 10,
        card.textWidth,
      );
      baseline += 8;
    }
    c.font = titleFont;
    c.fillStyle = ink.fg;
    card.title.forEach((line) => {
      c.fillText(line, textLeft, baseline, card.textWidth);
      baseline += 21;
    });
    if (card.detail.length) {
      baseline += 3;
      c.font = detailFont;
      c.fillStyle = ink.muted;
      card.detail.forEach((line) => {
        c.fillText(line, textLeft, baseline, card.textWidth);
        baseline += 18;
      });
    }
    const cx = left + card.w - layout.inset - 9;
    c.lineWidth = 1.5;
    c.lineCap = "round";
    c.lineJoin = "round";
    if (card.marker === "circle") {
      c.beginPath();
      c.arc(cx, cy, 8, 0, 2 * Math.PI);
      if (selected) {
        c.fillStyle = ink.accent;
        c.fill();
      } else {
        c.strokeStyle = ink.muted;
        c.stroke();
      }
    }
    if (selected && card.marker) {
      const scale = card.marker === "circle" ? 1 : 1.5;
      c.beginPath();
      c.moveTo(cx - 3.5 * scale, cy);
      c.lineTo(cx - 1.2 * scale, cy + 2.4 * scale);
      c.lineTo(cx + 3.8 * scale, cy - 2.8 * scale);
      c.strokeStyle = card.marker === "circle" ? ink.panel : ink.accent;
      c.stroke();
    } else if (card.marker === "chevron") {
      c.beginPath();
      c.moveTo(cx - 3, cy - 4);
      c.lineTo(cx + 1, cy);
      c.lineTo(cx - 3, cy + 4);
      c.strokeStyle = ink.muted;
      c.stroke();
    }
  }
  c.restore();
}
