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

  constructor(private client: MeliClient) {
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
        this.receipt(key).conversationId = id;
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
