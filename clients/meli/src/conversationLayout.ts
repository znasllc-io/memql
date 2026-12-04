import { paragraphFont, paragraphLeading, paragraphLines } from "./paragraphPages";

export type Speaker = "You" | "Meli";
export interface ConversationMessage { speaker: Speaker; text: string }
export interface SegmentLinks { previous?: () => void; next?: () => void }
export interface ConversationTurn extends SegmentLinks {
  request?: string;
  reply?: string;
  messages?: readonly ConversationMessage[];
  submission?: string;
  announcement?: string;
}

export function conversationMessages(turn: ConversationTurn): readonly ConversationMessage[] {
  if (turn.messages) return turn.messages;
  const messages: ConversationMessage[] = [];
  if (turn.request) messages.push({ speaker: "You", text: turn.request });
  if (turn.reply) messages.push({ speaker: "Meli", text: turn.reply });
  return messages;
}

export const speakerLabelHeight = 23;
const inlineLabelWidth = 41;

export interface ConversationPage {
  height: number;
  inline: boolean;
  inset: number;
  blocks: { speaker: Speaker; lines: string[]; top: number }[];
}

// Reserve only the part of the left touch target that falls inside the text
// column. On a wide screen the target fits entirely in the page margin.
export function scrollInset(left: number) { return Math.max(0, 48 - left); }

export function measureConversation(c: CanvasRenderingContext2D, turn: ConversationTurn,
  left: number, width: number, height: number): ConversationPage {
  const messages = conversationMessages(turn);
  const inline = height < speakerLabelHeight + paragraphLeading || (messages.length > 1 && height < 170);
  function measure(inset: number) {
    const measure = Math.max(1, Math.min(640, width - inset - (inline ? inlineLabelWidth : 0)));
    const blocks: ConversationPage["blocks"] = [];
    let total = 0;
    for (const {speaker, text} of messages) {
      if (blocks.length) total += inline ? 12 : 20;
      const lines = paragraphLines(c, text, measure).map(line => line.text);
      blocks.push({ speaker, lines, top: total });
      total += (inline ? 0 : speakerLabelHeight) + lines.length * paragraphLeading;
    }
    return { blocks, height: total, inset, inline };
  }
  const full = measure(0);
  const inset = scrollInset(left);
  return full.height > height && inset ? measure(inset) : full;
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
  c: CanvasRenderingContext2D, page: ConversationPage, x: number, y: number, ink: ConversationInk, viewport: { top:number; bottom:number },
) {
  for (const block of page.blocks) {
    const top = y + block.top;
    if (top >= viewport.bottom) break;
    if (top + (page.inline ? 0 : speakerLabelHeight) + paragraphLeading * block.lines.length > viewport.top)
      paintConversationMessage(c, block.speaker, block.lines, x, top, ink, page.inline, viewport);
  }
}
