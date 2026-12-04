import type { VisualProgress } from "./swarmProgress";
import type { Action } from "./Canvas";
import {
  paragraphLines,
  paragraphLeading,
  type TextLine,
} from "./paragraphPages";
import { diagramGeometry, type Diagram } from "./diagram";
import { maxUtilityPageSize, title } from "./scene";
import { collectionHeading } from "./collectionHeading";
import { exclusiveGroupEnd } from "./segmentedChoices";
import {
  layoutChoices,
  type WorkChoices,
  type ChoicesLayout,
} from "./workChoices";
import { layoutWorkControls, workControlRowHeight } from "./workControls";
import { feedbackHeader } from "./workFeedback";
import { measureConversation, type SegmentLinks, type ConversationPage, type ConversationTurn } from "./conversationLayout";
export type { ConversationTurn } from "./conversationLayout";

export interface DeckAnchor {
  group: string;
  start?: number; // Omit to follow the whole group.
}
export interface ChoiceDeckTrail {
  active: number;
  groups: {
    id: string;
    label: string;
    start: number;
    after?: DeckAnchor;
    open: (start?: number) => void;
  }[];
  authorityKey: string;
  revisionHistoryKey?: string;
  transition?: {
    serial: number;
    from: string;
    to: string;
    allowLayoutChange?: boolean;
    direction: "forward" | "backward";
  };
}
export type DeckSection =
  | { noun: string; choices: WorkChoices }
  | { noun: string; diagram: Diagram }
  | { noun: string; text: string };

export interface ChoiceDeck {
  progress?: VisualProgress;
  progressTotal?: number;
  sections?: DeckSection[];
  conversation?: ConversationTurn;
  filtered?: boolean;
  trail?: ChoiceDeckTrail;
  noun: string;
  choices: WorkChoices;
  start: number;
  origin?: number;
  limit?: number;
  sourceKey?: string;
  /** Shared scene geometry across this deck's search groups. */
  fitKey?: string;
  selectStart: (start: number) => void;
  controls: Action[];
  onPages?: (starts: number[], active: number) => void;
  notice?: string;
}
type Rect = { x: number; y: number; w: number; h: number; railRight?: number };
type Wrap = Parameters<typeof layoutChoices>[3];

export function continuationActions(links: SegmentLinks | undefined): Action[] {
  const actions: Action[] = [];
  if (links?.previous) actions.push({ label: "Previous conversation segment", glyph: "previous", invoke: links.previous });
  if (links?.next) actions.push({ label: "Next conversation segment", glyph: "next", invoke: links.next });
  return actions;
}

// Reserve both arrow targets before fitting any cards so page turns keep the
// footer stable even when a direction becomes unavailable.
function deckFooter(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  paging: boolean,
) {
  const compact = box.w < 700;
  const labels: Action[] = [
    ...(paging
      ? [
          { label: "Previous", glyph: "previous", invoke: () => {} },
          { label: "Next", glyph: "next", invoke: () => {} },
        ]
      : []),
    ...continuationActions(deck.conversation),
    ...deck.controls,
  ];
  const controls = layoutWorkControls(c, { actions: labels }, box.w, compact);
  return {
    controls,
    controlsY: box.y + box.h - controls.height,
    right: box.w,
  };
}

function layoutChoicePage(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  wrap: Wrap,
  feedbackCount: number,
  paging: boolean,
  cache?: DeckMeasureCache,
) {
  const railRight = box.railRight ?? box.x + box.w;
  const markerX = railRight - 22;
  const contentWidth = Math.max(1, Math.min(box.w, railRight - 44 - 12 - box.x));
  const footer = deckFooter(c, deck, { ...box, w: contentWidth }, paging);
  const feedback = feedbackHeader(contentWidth, feedbackCount);
  const available = footer.controlsY - box.y;
  const tight = available < 116;
  const noticeBeside = !!deck.notice && tight && feedback.captionWidth >= 235;
  const headerY = box.y + (feedbackCount ? 22 : 12);
  const headingWidth = noticeBeside
    ? Math.min(340, Math.floor(feedback.captionWidth * 0.57))
    : feedback.captionWidth;
  const headerHeight = Math.max(tight ? 24 : 32, feedback.height);
  const notice = deck.notice
    ? {
        x: noticeBeside ? box.x + headingWidth + 12 : box.x,
        y: noticeBeside ? headerY : box.y + headerHeight + 8,
        w: noticeBeside ? Math.max(1, feedback.captionWidth - headingWidth - 12) : contentWidth,
        text: deck.notice,
      }
    : undefined;
  const middleTop =
    box.y + headerHeight + (notice && !noticeBeside ? 20 : 0);
  const middle = {
    x: box.x,
    y: middleTop,
    w: contentWidth,
    h: Math.max(0, footer.controlsY - middleTop - (tight ? 2 : 10)),
  };
  // The rail belongs to the fixed shell. Its center must survive a wrapped
  // footer, a new contextual action, and the temporary generation footer.
  const railFooter = workControlRowHeight + (box.w < 400 ? 52 : 0);
  const railHeight = Math.max(0, box.h - railFooter);
  const railTight = railHeight < 116;
  const railTop = Math.min(box.h, railTight ? 24 : 32);
  const railBottom = Math.max(railTop, railHeight - (railTight ? 2 : 10));
  const markerY = box.y + (railTop + railBottom) / 2;
  let items = deck.choices.items;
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
  function measure(
    from: number,
    to: number,
    concise = middle.h < 115,
    availableHeight?: number,
  ): ChoicesLayout {
    const choices = { ...deck.choices, items: items.slice(from, to) };
    return layoutChoices(c, { title: "", choices }, middle.w, wrap, {
      columns,
      availableHeight,
      concise,
      inlineGroups: concise && middle.h < 70,
    });
  }

  // Test a segmented control as one widget. A single alternative in isolation
  // is a list row and can be taller than the complete icon control.
  const interiors = new Map<number, { start: number; end: number }>();
  if (deck.choices.layout === "segmented") {
    for (let start = 0; start < count;) {
      const end = exclusiveGroupEnd(items, start);
      if (end > start + 1) {
        const group = end - start <= limit && !(start < origin && origin < end)
          ? measure(start, end) : undefined;
        if (group?.cards[0]?.segment && group.height <= middle.h) {
          for (let i = start + 1; i < end; i++) interiors.set(i, { start, end });
        } else {
          // When the requested window or viewport cannot hold the group,
          // use ordinary choices throughout. A partial radio group would
          // give its keyboard users a different set of alternatives.
          if (items === deck.choices.items) items = items.slice();
          for (let i = start; i < end; i++) items[i] = { ...items[i]!, exclusiveGroup: undefined };
        }
      }
      start = end;
    }
  }
  const before = (i: number) => interiors.get(i)?.start ?? i;
  const after = (i: number) => interiors.get(i)?.end ?? i;

  // Measure outward from the requested boundary in both directions. For
  // “previous 5” this places the five preceding choices together, even when
  // their end is in the middle of a page from the previous layout.
  const geometry = [middle.w, middle.h, limit, origin].join("/");
  let fitted = cache?.choices.get(deck.choices);
  if (fitted?.key !== geometry) {
    const starts: number[] = [];
    for (let end = origin; end > 0;) {
      let start = after(Math.max(0, end - limit));
      while (start < before(end - 1) && measure(start, end).height > middle.h)
        start = after(start + 1);
      starts.push(start);
      end = start;
    }
    starts.reverse();
    for (let start = origin; start < count;) {
      starts.push(start);
      let end = before(Math.min(start + limit, count));
      if (measure(start, end).height > middle.h) {
        // Search only complete row/control boundaries. At these boundaries,
        // extending a page cannot decrease its measured height.
        let low = after(start + 1),
          high = before(end - 1);
        end = low;
        while (low <= high) {
          const test = after(Math.floor((low + high) / 2));
          if (measure(start, test).height <= middle.h) {
            end = test;
            low = after(test + 1);
          } else high = before(test - 1);
        }
      }
      start = end;
    }
    if (!starts.length) starts.push(0);
    fitted = { key: geometry, starts };
    cache?.choices.set(deck.choices, fitted);
  }
  const starts = fitted.starts;
  const nextBoundary = starts.findIndex((start) => start > requested);
  const active = (nextBoundary === -1 ? starts.length : nextBoundary) - 1;
  const from = starts[active]!,
    to = starts[active + 1] ?? count;
  let layout = measure(from, to, undefined, middle.h);
  if (layout.height > middle.h) layout = measure(from, to, true, middle.h);
  const pageSize = (index: number) =>
    (starts[index + 1] ?? count) - starts[index]!;
  const previous = active > 0;
  const next = active + 1 < starts.length;
  if (paging) {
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
  }
  const heading = collectionHeading(
    title(deck.noun),
    !!deck.filtered,
    from,
    to,
    count,
  );
  return {
    ...footer,
    middle,
    markerX,
    markerY,
    starts,
    active,
    layout,
    heading,
    headerY,
    feedbackY: box.y,
    headingWidth,
    notice,
    pageTitle: heading.announcement,
    contentY: centeredContent(middle, markerY, layout.height),
  };
}

// Use all the space on a short page. When a footer wraps or a notice takes
// another line, pin a full page inside the actual header/footer boundaries.
function centeredContent(box: Rect, center: number, height: number) {
  return Math.max(box.y, Math.min(center - height / 2, box.y + box.h - height));
}

type ChoiceFrame = ReturnType<typeof layoutChoicePage>;
interface SectionFrame extends ChoiceFrame {
  graph?: { diagram: Diagram; compact: boolean };
  paragraph?: string[];
  conversationPage?: ConversationPage;
  pageLabels?: string[];
}
export class DeckMeasureCache {
  readonly choices = new WeakMap<
    WorkChoices,
    { key: string; starts: number[] }
  >();
  readonly paragraphs = new WeakMap<
    DeckSection,
    { width: number; lines: TextLine[] }
  >();
}
function pageAt(starts: number[], offset: number) {
  const next = starts.findIndex((start) => start > offset);
  return Math.max(0, (next < 0 ? starts.length : next) - 1);
}

// Sections keep offsets in the underlying records, branches, or text. Resizing
// a viewport can change page counts without changing which part we are reading.
function layoutDeckWithFooter(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  wrap: Wrap,
  feedbackCount: number,
  paging: boolean,
  cache?: DeckMeasureCache,
): SectionFrame {
  const sections: (DeckSection | { noun: string; conversation: ConversationTurn })[] | undefined = deck.conversation
    ? [{ noun: "Conversation", conversation: deck.conversation }]
    : deck.sections;
  if (!sections?.length)
    return layoutChoicePage(c, deck, box, wrap, feedbackCount, paging, cache);
  const shell = layoutChoicePage(c, deck, box, wrap, feedbackCount, paging);
  const { middle } = shell;
  const starts: number[] = [],
    labels: string[] = [];
  let base = 0,
    active = 0,
    frame: SectionFrame = shell;
  for (const section of sections) {
    const local = Math.max(0, deck.start - base);
    let extent: number, pages: number[], ranges: string[];
    let body: SectionFrame;
    if ("choices" in section) {
      body = layoutChoicePage(
        c,
        {
          ...deck,
          noun: section.noun,
          choices: section.choices,
          start: local,
          origin: 0,
        },
        box,
        wrap,
        feedbackCount,
        paging,
        cache,
      );
      pages = body.starts;
      extent = section.choices.items.length;
      ranges = pages.map(
        (from, i) =>
          collectionHeading(
            section.noun,
            false,
            from,
            pages[i + 1] ?? extent,
            extent,
          ).announcement,
      );
    } else if ("diagram" in section) {
      const graph = section.diagram;
      extent = graph.branches.length;
      const compact = diagramGeometry(middle.w, 1).height > middle.h;
      let size = Math.min(6, deck.limit ?? 6, extent) || 1;
      while (
        size > 1 &&
        diagramGeometry(middle.w, size, compact).height > middle.h
      )
        size--;
      pages = Array.from(
        { length: Math.max(1, Math.ceil(extent / size)) },
        (_, i) => i * size,
      );
      const page = Math.min(pages.length - 1, Math.floor(local / size));
      const from = pages[page]!,
        to = Math.min(extent, from + size);
      const diagram = { ...graph, branches: graph.branches.slice(from, to) };
      const height = diagramGeometry(
        middle.w,
        diagram.branches.length,
        compact,
      ).height;
      const heading = collectionHeading(section.noun, false, from, to, extent);
      body = {
        ...shell,
        graph: { diagram, compact },
        heading,
        pageTitle: heading.announcement,
        contentY: centeredContent(middle, shell.markerY, height),
      };
      ranges = pages.map(
        (start) =>
          collectionHeading(
            section.noun,
            false,
            start,
            Math.min(extent, start + size),
            extent,
          ).announcement,
      );
    } else if ("conversation" in section) {
      const turn = section.conversation;
      const page = measureConversation(c, turn, middle.x, middle.w, middle.h);
      pages = [0];
      extent = 1;
      const messages = page.blocks.length;
      const detail = messages + (messages === 1 ? " message" : " messages");
      ranges = [section.noun + ", " + detail];
      const heading = { label: section.noun, detail, announcement: ranges[0]! };
      body = { ...shell, conversationPage: page, heading, pageTitle: heading.announcement,
        contentY: centeredContent(middle, shell.markerY, page.height) };
    } else {
      // Text has no height limit in a backend result. Wrap the full value and
      // partition it at line boundaries using the measured space between rails.
      const width = Math.max(1, middle.w - 20);
      let measured = cache?.paragraphs.get(section);
      if (!measured || measured.width !== width) {
        measured = { width, lines: paragraphLines(c, section.text, width) };
        cache?.paragraphs.set(section, measured);
      }
      const lines = measured.lines;
      const size = Math.max(1, Math.floor(middle.h / paragraphLeading));
      pages = [];
      for (let i = 0; i < lines.length; i += size) pages.push(lines[i]!.offset);
      extent = section.text.length + 1;
      const page = pageAt(pages, local);
      const paragraph = lines
        .slice(page * size, (page + 1) * size)
        .map((line) => line.text);
      const heading = {
        label: section.noun,
        detail: pages.length === 1 ? "Text" : page + 1 + " of " + pages.length,
        announcement:
          section.noun +
          (pages.length === 1
            ? ", Text"
            : ", " + (page + 1) + " of " + pages.length),
      };
      body = {
        ...shell,
        paragraph,
        heading,
        pageTitle: heading.announcement,
        contentY: centeredContent(middle, shell.markerY, paragraph.length * paragraphLeading),
      };
      ranges = pages.map(
        (_, i) =>
          section.noun +
          (pages.length === 1 ? "" : ", " + (i + 1) + " of " + pages.length),
      );
    }
    if (base <= deck.start || !starts.length) {
      frame = body;
      active = starts.length + pageAt(pages, local);
    }
    for (const page of pages) starts.push(base + page);
    for (const label of ranges) labels.push(label);
    base += Math.max(1, extent);
  }
  function turn(
    index: number,
    label: string,
    glyph: "previous" | "next",
  ): Action {
    return {
      label,
      glyph,
      disabled: index < 0 || index >= starts.length,
      invoke: () => {
        if (starts[index] !== undefined) deck.selectStart(starts[index]!);
      },
    };
  }
  if (paging) {
    frame.controls.buttons[0]!.action = turn(
      active - 1,
      "Previous group",
      "previous",
    );
    frame.controls.buttons[1]!.action = turn(active + 1, "Next group", "next");
  }
  return { ...frame, starts, active, pageLabels: labels };
}

export function layoutChoiceDeck(
  c: CanvasRenderingContext2D,
  deck: ChoiceDeck,
  box: Rect,
  wrap: Wrap,
  feedbackCount: number,
  cache?: DeckMeasureCache,
): SectionFrame {
  const first = deck.sections?.[0];
  let count = deck.choices.items.length;
  let limit = Math.min(deck.limit || maxUtilityPageSize, maxUtilityPageSize);
  if (first) {
    if ("choices" in first) count = first.choices.items.length;
    else if ("diagram" in first) {
      count = first.diagram.branches.length;
      limit = Math.min(limit, 6);
    } else count = 0;
  }
  // Multiple sections and explicit item limits already require pagination.
  // Otherwise first fit all content using the space a pager-free footer gives it.
  if ((deck.sections?.length ?? 0) <= 1 && count <= limit) {
    const single = layoutDeckWithFooter(
      c,
      deck,
      box,
      wrap,
      feedbackCount,
      false,
      cache,
    );
    if (single.starts.length <= 1) return single;
  }
  return layoutDeckWithFooter(c, deck, box, wrap, feedbackCount, true, cache);
}
