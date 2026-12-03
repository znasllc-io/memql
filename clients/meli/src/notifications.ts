import { MeliFailure, supportId } from "./problems";
import type { Request } from "./data";

export type NoticeArea =
  | "hive"
  | "work"
  | "calendar"
  | "apps"
  | "notifications"
  | "workspace";
export interface WorkspaceNotice {
  delivery: string;
  at: number;
  area: NoticeArea;
  kind: "connection" | "request";
  message: string;
  errorId?: string;
}
const retention = 30 * 86400000;
const recentWindow = 5 * 60000;
const areas: readonly NoticeArea[] = [
  "hive",
  "work",
  "calendar",
  "apps",
  "notifications",
  "workspace",
];

function restore(key: string): WorkspaceNotice[] {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(key) || "[]");
    return Array.isArray(parsed)
      ? parsed
          .filter(
            (n): n is WorkspaceNotice =>
              n &&
              areas.includes(n.area) &&
              (n.kind === "connection" || n.kind === "request") &&
              typeof n.delivery === "string" &&
              /^[a-f\d-]{36}$/.test(n.delivery) &&
              typeof n.message === "string" &&
              n.message.length <= 300 &&
              Number.isFinite(n.at) &&
              n.at <= Date.now() &&
              n.at >= Date.now() - retention &&
              (!n.errorId || supportId(n) === n.errorId),
          )
          .slice(0, 48)
      : [];
  } catch {
    return [];
  }
}

// An inbox belongs to one verified identity/scope. Only the fixed category,
// occurrence time and idempotency key are sent when a server reference is missing.
export class NoticeInbox {
  private rows: WorkspaceNotice[];
  private subscribers = new Set<() => void>();
  private lastObserved = new Map<string, number>();
  private pending = false;
  private stopped = false;
  private retryAt = 0;
  private interval = 0;

  constructor(
    private key: string,
    private request: Request,
  ) {
    this.rows = restore(key);
  }
  snapshot = () => this.rows;
  subscribe = (listener: () => void) => {
    this.subscribers.add(listener);
    return () => {
      this.subscribers.delete(listener);
    };
  };
  private publish(rows: WorkspaceNotice[]) {
    this.rows = rows;
    try {
      localStorage.setItem(this.key, JSON.stringify(rows));
    } catch {}
    this.subscribers.forEach((fn) => fn());
  }
  record = (
    failure: MeliFailure,
    area: NoticeArea,
    kind: WorkspaceNotice["kind"] = "request",
  ) => {
    const now = Date.now(),
      key = kind + "/" + area + "/" + failure.message;
    const previous = this.rows.find(
      (row) =>
        (failure.errorId && row.errorId === failure.errorId) ||
        (row.kind === kind &&
          row.area === area &&
          row.message === failure.message &&
          !(area === "work" && failure.errorId && row.errorId && failure.errorId !== row.errorId) &&
          now - (this.lastObserved.get(key) ?? row.at) < recentWindow),
    );
    this.lastObserved.set(key, now);
    if (previous) {
      if (!previous.errorId && failure.errorId)
        this.publish(
          this.rows.map((row) =>
            row === previous ? { ...row, errorId: failure.errorId } : row,
          ),
        );
      return previous.delivery;
    }
    const notice = {
      area,
      kind,
      delivery: crypto.randomUUID(),
      at: now,
      message: failure.message,
      errorId: failure.errorId,
    };
    this.publish(
      [notice, ...this.rows.filter((row) => now - row.at < retention)].slice(
        0,
        48,
      ),
    );
    if (!failure.errorId) void this.flush();
    return notice.delivery;
  };
  private syncStorage = (event: StorageEvent) => {
    if (event.key !== this.key) return;
    this.rows = restore(this.key);
    this.subscribers.forEach((fn) => fn());
  };
  start = () => {
    this.stopped = false;
    void this.flush();
    const timer = window.setInterval(this.flush, 60000);
    window.addEventListener("online", this.retry);
    window.addEventListener("storage", this.syncStorage);
    return () => {
      this.stopped = true;
      window.clearInterval(timer);
      window.removeEventListener("online", this.retry);
      window.removeEventListener("storage", this.syncStorage);
    };
  };
  retry = () => {
    this.retryAt = 0;
    void this.flush();
  };
  private flush = async () => {
    if (this.pending || this.stopped || Date.now() < this.retryAt) return;
    this.pending = true;
    try {
      for (const n of this.rows.filter(
        (row) => !row.errorId && Date.now() - row.at < retention,
      )) {
        if (this.stopped) break;
        const response = await this.request("/meli/incidents", "POST", {
          delivery: n.delivery,
          kind: n.kind,
          area: n.area,
          at: new Date(n.at).toISOString(),
        });
        if (this.stopped) break;
        const id = supportId(response);
        if (!id) throw Error("Missing incident receipt");
        this.publish(
          this.rows.map((row) =>
            row.delivery === n.delivery && !row.errorId
              ? { ...row, errorId: id }
              : row,
          ),
        );
        this.retryAt = this.interval = 0;
      }
    } catch (err) {
      // Reporting failures never create another incident. A recovered connection
      // wakes pending delivery. Respect a full actor quota for the hour.
      this.interval =
        (err as { status?: number })?.status === 429
          ? 3600000
          : Math.min(3600000, Math.max(60000, this.interval * 2));
      this.retryAt = Date.now() + this.interval;
    } finally {
      this.pending = false;
    }
  };
}
