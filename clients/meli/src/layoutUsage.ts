import type { Request } from "./data";

export type LayoutAction = "open" | "select" | "search" | "filter" | "page" | "default" | "like" | "dislike" | "cancel";
type AskIntent = "ask.search" | "ask.compare" | "ask.explain" | "ask.edit";

function submitUsage(request: Request, shape: string, action: LayoutAction | AskIntent, presentation?: string, eventId?: string) {
  if (!/^[a-f0-9]{64}$/.test(shape)) return;
  void request(`/meli/scenes/${shape}/usage`, "POST", {
    action, presentation, eventId: eventId ?? crypto.randomUUID(),
  }).catch(() => {});
}

// Interaction hints never block the action the user selected.
export function observeLayoutAction(request: Request, shape: string, action: LayoutAction, presentation?: string, eventId?: string) {
  submitUsage(request, shape, action, presentation, eventId);
}

// Only the category leaves the composer. Unknown intents supply no signal.
export function observeLayoutAsk(request: Request, shape: string, words: string, presentation?: string) {
  const intents: [RegExp, AskIntent][] = [
    [/^(?:find|search|filter|look up|where (?:is|are))\b/i, "ask.search"],
    [/^(?:compare|contrast|what(?:’s|'s| is) the difference)\b/i, "ask.compare"],
    [/^(?:explain|describe|summarize|what (?:does|is|are)|why|how does)\b/i, "ask.explain"],
    [/^(?:edit|change|update|rename|set)\b/i, "ask.edit"],
  ];
  const text = words.trim().replace(/^(?:(?:can|could|would) you\s+)?(?:please\s+)?/i, "");
  const intent = intents.find(([match]) => match.test(text))?.[1];
  if (intent) submitUsage(request, shape, intent, presentation);
}
