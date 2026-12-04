import type { CanvasPosition, Place } from "../navigation";
import { Receipt } from "../receipt";
import type { MeliClient } from "./client";
import { ConversationSession } from "./conversation";

// A blank work page already owns a receipt before its first prompt acquires a
// conversation ID. Keep that same owner across rail turns and background replies.
export class WorkSessions {
  readonly directory: ConversationSession;
  readonly receipts = new Map<string, Receipt>();
  private conversations = new Map<string, ConversationSession>();
  private aliases = new Map<string, string>();

  constructor(private client: MeliClient, private boundaryScope?: string) {
    this.directory = new ConversationSession(client);
  }

  key(place: Place, position: CanvasPosition) {
    if (place.receiptId) return place.receiptId;
    if (position.receiptId) return position.receiptId;
    let key: string | undefined;
    if (place.type === "session") {
      if (place.id) key = this.aliases.get(place.id) ?? place.id;
      else if (place.run) key = "run/" + place.run;
    }
    position.receiptId = key ?? crypto.randomUUID();
    return position.receiptId;
  }

  receipt(key: string) {
    let receipt = this.receipts.get(key);
    if (!receipt) {
      receipt = new Receipt();
      this.receipts.set(key, receipt);
    }
    return receipt;
  }

  // Navigation-only boundaries are local to the signed-in browser. The actual
  // turns, action evidence and approval history always come from the server.
  private boundaryKey(conversation: string) {
    return "meli.ask.boundaries." + JSON.stringify([this.boundaryScope, conversation]);
  }

  private readBoundaries(conversation: string): string[] {
    if (!this.boundaryScope) return [];
    try {
      const stored: unknown = JSON.parse(localStorage.getItem(this.boundaryKey(conversation)) ?? "[]");
      return Array.isArray(stored) ? stored.slice(-256).filter((id): id is string =>
        typeof id === "string" && id.length <= 128) : [];
    } catch { return []; }
  }

  interrupt(key: string, turnId: string) {
    const receipt = this.receipt(key);
    receipt.interruptedAfter.add(turnId);
    if (!this.boundaryScope || !receipt.conversationId) return;
    const id = receipt.conversationId;
    try {
      const all = new Set([...this.readBoundaries(id), ...receipt.interruptedAfter]);
      localStorage.setItem(this.boundaryKey(id), JSON.stringify([...all].slice(-256)));
    } catch { /* The live receipt still has its boundary if storage is unavailable. */ }
  }

  find(key: string) {
    return this.conversations.get(key);
  }

  open(key: string) {
    const existing = this.find(key);
    if (existing) return existing;
    const session = new ConversationSession(this.client);
    this.conversations.set(key, session);
    session.subscribe(() => {
      const id = session.getSnapshot().selectedId;
      if (id) {
        if (!this.aliases.has(id)) this.aliases.set(id, key);
        const receipt = this.receipt(key);
        if (receipt.conversationId !== id) {
          receipt.conversationId = id;
          for (const turn of this.readBoundaries(id)) receipt.interruptedAfter.add(turn);
        }
      }
    });
    return session;
  }

  activate() {
    this.directory.activate();
    for (const session of this.conversations.values()) session.activate();
  }

  dispose() {
    this.directory.dispose();
    for (const session of this.conversations.values()) session.dispose();
  }
}
