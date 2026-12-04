import type { Action } from "./Canvas";
import { maxUtilityPageSize, title } from "./scene";
import {
  layoutChoices,
  type WorkChoices,
  type ChoicesLayout,
} from "./workChoices";
import { layoutWorkControls } from "./workControls";
import { feedbackHeight } from "./workFeedback";

export interface ChoiceDeck {
  noun: string;
  choices: WorkChoices;
  start: number;
  origin?: number;
  limit?: number;
  sourceKey?: string;
  selectStart: (start: number) => void;
  controls: Action[];
  onPages?: (starts: number[], active: number) => void;
  notice?: string;
}
type Rect = { x: number; y: number; w: number; h: number };
type Wrap = Parameters<typeof layoutChoices>[3];

// Reserve the widest paging labels before fitting any cards. Reaching a short
// final page or disabling Previous must never move Save or change capacity.
function deckFooter(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  feedbackCount: number,
) {
  const compact = box.w < 700;
  const labels: Action[] = [
    { label: "Previous " + maxUtilityPageSize, invoke: () => {} },
    { label: "Next " + maxUtilityPageSize, invoke: () => {} },
    ...deck.controls,
  ];
  const controls = layoutWorkControls(c, { actions: labels }, box.w, compact);
  const width = Math.max(...controls.buttons.map((b) => b.x + b.w));
  const stacked = feedbackCount > 0 && width + 12 + feedbackCount * 44 > box.w;
  const feedbackH = feedbackCount ? feedbackHeight : 0;
  const bottom = box.y + box.h;
  const footerH = stacked
    ? controls.height + feedbackH
    : Math.max(controls.height, feedbackH);
  return {
    controls,
    controlsY: bottom - footerH,
    feedbackY: bottom - feedbackH,
    right: box.w,
  };
}

export function layoutChoiceDeck(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  wrap: Wrap,
  feedbackCount: number,
) {
  const footer = deckFooter(c, deck, box, feedbackCount);
  const rail = box.w < 410 ? 32 : 46;
  const middle = {
    x: box.x,
    y: box.y,
    w: Math.max(1, box.w - rail),
    h: Math.max(0, footer.controlsY - box.y - (box.h < 200 ? 4 : 10)),
  };
  const markerY = middle.y + middle.h / 2;
  const markerX = box.x + box.w - rail / 2;
  const items = deck.choices.items;
  const count = items.length;
  const limit = Math.max(
    1,
    Math.min(maxUtilityPageSize, Math.floor(deck.limit || maxUtilityPageSize)),
  );
  const origin = Math.min(count, Math.max(0, Math.floor(deck.origin || 0)));
  const requested = Math.min(
    Math.max(0, count - 1),
    Math.max(0, Math.floor(deck.start || 0)),
  );
  const columns = Math.max(
    1,
    Math.min(6, Math.floor((middle.w + 10) / (middle.w < 460 ? 130 : 205))),
  );
  const name = title(deck.noun);
  const caption = (from: number, to: number) =>
    count ? name + " " + (from + 1) + "–" + to + " of " + count : "";

  function measure(
    from: number,
    to: number,
    concise = middle.h < 115,
  ): ChoicesLayout {
    const choices = { ...deck.choices, items: items.slice(from, to) };
    const heading = caption(from, to);
    const entry = { title: heading, detail: deck.notice, choices };
    const layout = layoutChoices(c, entry, middle.w, wrap, {
      columns,
      concise,
    });
    if (to === from || layout.height <= middle.h) return layout;
    // With only one short row of vertical space, put its range beside it.
    // Reserve this treatment for a view that cannot fit a normal caption.
    if (
      concise &&
      middle.h >= 44 &&
      middle.h < 75 &&
      middle.w >= 300 &&
      !deck.notice
    ) {
      c.save();
      c.font = "580 13px Inter, system-ui, sans-serif";
      const labelW = Math.min(
        middle.w / 2,
        Math.ceil(c.measureText(heading).width) + 18,
      );
      c.restore();
      const body = layoutChoices(
        c,
        { title: "", choices },
        middle.w - labelW,
        wrap,
        {
          columns: Math.max(1, columns - 1),
          concise: true,
        },
      );
      for (const card of body.cards) card.x += labelW;
      for (const line of body.separators) line.x += labelW;
      if (!body.captions.length) {
        body.captions.push({
          lines: [heading],
          y: (body.height - 13) / 2,
          size: 13,
        });
        body.width = middle.w;
        return body;
      }
    }
    return layout;
  }

  // Measure outward from the requested boundary in both directions. For
  // “previous 5” this places the five preceding choices together, even when
  // their end is in the middle of a page from the previous layout.
  const starts: number[] = [];
  for (let end = origin; end > 0; ) {
    let start = Math.max(0, end - limit);
    while (start < end - 1 && measure(start, end).height > middle.h) start++;
    starts.push(start);
    end = start;
  }
  starts.reverse();
  for (let start = origin; start < count; ) {
    starts.push(start);
    let end = Math.min(start + limit, count);
    if (measure(start, end).height > middle.h) {
      // With a fixed first item and column widths, adding cards can only
      // increase the number or height of rows.
      let low = start + 1,
        high = end - 1;
      end = low;
      while (low <= high) {
        const test = Math.floor((low + high) / 2);
        if (measure(start, test).height <= middle.h) {
          end = test;
          low = test + 1;
        } else high = test - 1;
      }
    }
    start = end;
  }
  if (!starts.length) starts.push(0);
  const nextBoundary = starts.findIndex((start) => start > requested);
  const active = (nextBoundary === -1 ? starts.length : nextBoundary) - 1;
  const from = starts[active]!,
    to = starts[active + 1] ?? count;
  let layout = measure(from, to);
  if (layout.height > middle.h) layout = measure(from, to, true);
  const pageSize = (index: number) =>
    (starts[index + 1] ?? count) - starts[index]!;
  const previous = active > 0;
  const next = active + 1 < starts.length;
  footer.controls.buttons[0]!.action = {
    label: previous ? "Previous " + pageSize(active - 1) : "Previous",
    glyph: "previous",
    disabled: !previous,
    invoke: () => {
      if (previous) deck.selectStart(starts[active - 1]!);
    },
  };
  footer.controls.buttons[1]!.action = {
    label: next ? "Next " + pageSize(active + 1) : "Next",
    glyph: "next",
    disabled: !next,
    invoke: () => {
      if (next) deck.selectStart(starts[active + 1]!);
    },
  };
  return {
    ...footer,
    middle,
    markerX,
    markerY,
    starts,
    active,
    layout,
    pageTitle: caption(starts[active]!, starts[active + 1] ?? count),
    contentY: markerY - layout.height / 2,
  };
}
