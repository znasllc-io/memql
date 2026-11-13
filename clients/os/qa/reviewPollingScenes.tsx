import type { ComponentType, ReactElement, ReactNode } from "react";
import { AutomationsSection } from "../src/apps/cluster/automations/AutomationsSection";
import type { ReviewPollingStatus } from "../src/apps/cluster/automations/ReviewPolling";
import { withSession } from "../test/deployables/harness";

type Frame = ComponentType<{ fallback: string; children: ReactNode }>;
// In-memory fixtures only. No invitations, mail provider, or live settings.
export function reviewPollingScenes(Frame: Frame) {
  const scene = (state: "normal" | "active" | "expired" | "refused" | "write-refused" | "pending") => ({
    role: "owner",
    connect: () => {
      const now = new Date().toISOString();
      const normal: ReviewPollingStatus = { mayManage: true, defaultIntervalMinutes: 15, intervalMinutes: 15, overrideActive: false, overrideIntervalMinutes: 0, startedAt: "", expiresAt: "", lastStartedAt: "", nextEligibleAt: "", serverNow: now };
      let status: ReviewPollingStatus = state === "active" || state === "write-refused"
        ? { ...normal, intervalMinutes: 3, overrideIntervalMinutes: 3, overrideActive: true, startedAt: now, expiresAt: new Date(Date.parse(now) + 5 * 3600_000).toISOString() }
        : state === "expired" ? { ...normal, startedAt: new Date(Date.parse(now) - 5 * 3600_000).toISOString(), expiresAt: now } : normal;
      return { query: {
        automationGraph: async () => ({ rows: () => [{ name: "fyloAskBuyersForReviews", stratum: 0, schedule: "0 * * * * *", mode: { kind: "single" }, writes: [], publishes: [], opaque: ["builtin reviewsPollDueRequests"], edgesOut: [] }] }),
        automationLoopStops: async () => ({ rows: () => [] }),
        executeNamed: async (name: string, call: string) => {
          if (state === "pending") return new Promise(() => {});
          if (state === "refused") throw new Error("reviews: Only the cluster's operators can manage invitation polling.");
          if (state === "write-refused" && name !== "reviewsPollingStatus") throw new Error("The settings write is unavailable. Try again.");
          if (name === "reviewsStartPollingOverride") {
            const interval = Number(call.match(/intervalMinutes: (\d+)/)?.[1]);
            const duration = Number(call.match(/durationMinutes: (\d+)/)?.[1]);
            status = { ...normal, intervalMinutes: interval, overrideIntervalMinutes: interval, overrideActive: true, startedAt: now, expiresAt: new Date(Date.parse(now) + duration * 60_000).toISOString() };
          }
          if (name === "reviewsCancelPollingOverride") status = { ...normal };
          return { rows: () => [status] };
        },
      } };
    },
    wrap: (element: ReactElement) => withSession(element, { role: "owner" }),
    render: () => <Frame fallback="System automations"><AutomationsSection /></Frame>,
  });
  return {
    "review-polling": scene("normal"),
    "review-polling-active": scene("active"),
    "review-polling-expired": scene("expired"),
    "review-polling-refused": scene("refused"),
    "review-polling-write-refused": scene("write-refused"),
    "review-polling-pending": scene("pending"),
  };
}
