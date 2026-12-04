import { useEffect, useReducer } from "react";
import { InputHint } from "./problems";
import { record } from "./scene";

export type LayoutRecovery =
  | { kind: "retry" | "newAttempt" | "revise" | "none" }
  | { kind: "retryAfter"; retryAt: number; localDeadline: number; monotonicDeadline: number };

export class LayoutRequestHint extends InputHint {
  constructor(message: string, readonly status: number, readonly recovery: LayoutRecovery, readonly dailyLimit = false) {
    super(message);
  }
}

function recoveryForStatus(status?: number): LayoutRecovery {
  if (status === 422) return { kind: "revise" };
  if (status === 410) return { kind: "newAttempt" };
  if (status === undefined || status === 409 || status >= 500) return { kind: "retry" };
  return { kind: "none" };
}

export function failureRecovery(error: unknown): LayoutRecovery {
  if (error instanceof LayoutRequestHint) return error.recovery;
  return recoveryForStatus(record(error) && typeof error.status === "number" ? error.status : undefined);
}

export function readLayoutRecovery(response: Response, data: unknown): LayoutRecovery {
  const metadata = record(data) && record(data.recovery) ? data.recovery : undefined;
  if (response.status !== 409 && response.status !== 429) {
    const kind = metadata?.kind;
    if (kind === "retry" || kind === "newAttempt" || kind === "revise" || kind === "none") return { kind };
    return recoveryForStatus(response.status);
  }
  const timestamp = (value: unknown) => typeof value === "string" ? Date.parse(value) : NaN;
  const received = Date.now();
  let serverNow = timestamp(metadata?.serverTime);
  if (!Number.isFinite(serverNow)) serverNow = timestamp(response.headers.get("Date"));
  if (!Number.isFinite(serverNow)) serverNow = received;
  let retryAt = metadata?.kind === "retryAfter" ? timestamp(metadata.retryAt) : NaN;
  if (!Number.isFinite(retryAt)) {
    const header = response.headers.get("Retry-After")?.trim();
    retryAt = header && /^\d+$/.test(header) ? serverNow + Number(header) * 1000 : timestamp(header);
  }
  if (!Number.isFinite(retryAt)) return recoveryForStatus(response.status);
  const delay = Math.max(0, retryAt - serverNow);
  return { kind: "retryAfter", retryAt, localDeadline: received + delay,
    monotonicDeadline: performance.now() + delay };
}

export function remainingWait(recovery?: LayoutRecovery) {
  if (recovery?.kind !== "retryAfter") return 0;
  // The server supplies the interval even when the device clock is skewed.
  // Wall time includes device sleep; monotonic time survives a backwards clock adjustment.
  return Math.max(0, Math.min(recovery.localDeadline - Date.now(), recovery.monotonicDeadline - performance.now()));
}

function countdown(ms: number) {
  const seconds = Math.ceil(ms / 1000);
  const pad = (n: number) => String(n).padStart(2, "0");
  if (seconds >= 3600) {
    const minutes = Math.ceil(seconds / 60);
    return Math.floor(minutes / 60) + "h " + pad(minutes % 60) + "m";
  }
  if (seconds >= 60) return Math.floor(seconds / 60) + "m " + pad(seconds % 60) + "s";
  return seconds + "s";
}

export function useRecoveryCountdown(recovery?: LayoutRecovery): string | undefined {
  const [, redraw] = useReducer((n: number) => n + 1, 0);
  useEffect(() => {
    if (recovery?.kind !== "retryAfter") return;
    let timer: number | undefined;
    function refresh() {
      window.clearTimeout(timer);
      redraw();
      const ms = remainingWait(recovery);
      if (!ms || document.hidden) return;
      const unit = ms > 3600000 ? 60000 : 1000;
      timer = window.setTimeout(refresh, Math.max(1, ms % unit || unit));
    }
    refresh();
    document.addEventListener("visibilitychange", refresh);
    window.addEventListener("pageshow", refresh);
    window.addEventListener("focus", refresh);
    return () => {
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", refresh);
      window.removeEventListener("pageshow", refresh);
      window.removeEventListener("focus", refresh);
    };
  }, [recovery]);
  const ms = remainingWait(recovery);
  return ms > 0 ? countdown(ms) : undefined;
}
