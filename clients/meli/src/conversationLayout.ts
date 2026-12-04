import { paragraphFont, paragraphLeading, paragraphLines, type TextLine } from "./paragraphPages";

export interface ConversationTurn {
  request: string;
  reply: string;
}
export type Speaker = "You" | "Meli";
interface MessageLines { speaker: Speaker; lines: TextLine[]; }
export interface ConversationMeasure {
  width: number;
  request: string;
  reply: string;
  messages: MessageLines[];
}
export interface ConversationPage {
  start: number;
  height: number;
  inline: boolean;
  blocks: { speaker: Speaker; lines: string[]; top: number }[];
}

export const speakerLabelHeight = 23;
const messageGap = 20;
const inlineLabelWidth = 41;

// Offsets span the original request, a separator, then the original reply.
// Rewrapping can therefore keep the reader on the same passage after resizing.
export function fitConversation(
  c: CanvasRenderingContext2D, turn: ConversationTurn, width: number, height: number,
  cache?: WeakMap<ConversationTurn, ConversationMeasure>,
) {
  // When the shell leaves only a few text lines, put the speaker beside the
  // message to keep a short exchange together and preserve the action row.
  const inline = height < speakerLabelHeight + paragraphLeading || (!!turn.request && !!turn.reply && height < 170);
  const measure = Math.max(1, Math.min(640, width - (inline ? inlineLabelWidth : 0)));
  let saved = cache?.get(turn);
  if (!saved || saved.width !== measure || saved.request !== turn.request || saved.reply !== turn.reply) {
    const messages: MessageLines[] = [];
    if (turn.request) messages.push({ speaker: "You", lines: paragraphLines(c, turn.request, measure) });
    if (turn.reply) messages.push({
      speaker: "Meli", lines: paragraphLines(c, turn.reply, measure)
        .map(line => ({ text: line.text, offset: turn.request.length + 1 + line.offset })),
    });
    saved = { ...turn, width: measure, messages };
    cache?.set(turn, saved);
  }

  const pages: ConversationPage[] = [];
  function newPage(start: number) {
    const page: ConversationPage = { start, height: 0, inline, blocks: [] };
    pages.push(page);
    return page;
  }
  let page = newPage(0);
  const heading = inline ? 0 : speakerLabelHeight;
  for (const { speaker, lines } of saved.messages) {
    let i = 0;
    while (i < lines.length) {
      const top = page.height + (page.blocks.length ? (inline ? 12 : messageGap) : 0);
      const capacity = Math.floor((height - top - heading) / paragraphLeading);
      // A speaker's label always travels with their first line. Keep a short
      // message together when it can fit in full at the top of the next page.
      if (page.blocks.length && (capacity < 1 ||
          capacity < lines.length && heading + lines.length * paragraphLeading <= height)) {
        page = newPage(lines[i]!.offset);
        continue;
      }
      const content = lines.slice(i, i + Math.max(1, capacity));
      page.blocks.push({ speaker, lines: content.map(line => line.text), top });
      page.height = top + heading + content.length * paragraphLeading;
      i += content.length;
      if (i < lines.length) page = newPage(lines[i]!.offset);
    }
  }
  return pages;
}

type ConversationInk = { fg: string; muted: string; accent: string };

export function paintConversationMessage(
  c: CanvasRenderingContext2D, speaker: Speaker, lines: string[], x: number, y: number,
  ink: ConversationInk, inline = false, viewport?: { top: number; bottom: number },
) {
  c.save();
  c.textAlign = "left";
  c.textBaseline = "middle";
  c.font = "620 13px Inter, system-ui, sans-serif";
  c.fillStyle = speaker === "You" ? ink.muted : ink.accent;
  c.fillText(speaker, x, y + 11);
  const bodyTop = y + (inline ? 0 : speakerLabelHeight);
  const from = viewport ? Math.max(0, Math.floor((viewport.top - bodyTop) / paragraphLeading)) : 0;
  const to = viewport ? Math.min(lines.length, Math.ceil((viewport.bottom - bodyTop) / paragraphLeading)) : lines.length;
  c.fillStyle = ink.fg;
  c.font = paragraphFont;
  for (let i = from; i < to; i++)
    c.fillText(lines[i]!, x + (inline ? inlineLabelWidth : 0), bodyTop + (i + 0.5) * paragraphLeading);
  c.restore();
}

export function paintConversation(
  c: CanvasRenderingContext2D, page: ConversationPage, x: number, y: number, ink: ConversationInk,
) {
  for (const block of page.blocks)
    paintConversationMessage(c, block.speaker, block.lines, x, y + block.top, ink, page.inline);
}
