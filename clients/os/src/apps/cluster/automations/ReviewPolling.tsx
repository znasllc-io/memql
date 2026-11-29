import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import type { QueryClient } from "@znasllc-io/memql-sdk-core/client";

import { AutoRefresh, Button, Caption, ContentSkeleton, Details, DetailsSection, Input, Notice, SettingRow } from "../../../kit";
import { ActionBar, type Act } from "../../../kit/ActionBar";
import { PageHelp } from "../../../kit/pageHelp";
import { useOsConnection } from "../../../live/connection";
import { useSessionIfPresent } from "../../../chrome/access";
import { holds } from "../../../system/roles";

export type PollingQuery = Pick<QueryClient, "executeNamed">;
export interface ReviewPollingStatus {
  mayManage: boolean;
  defaultIntervalMinutes: number;
  intervalMinutes: number;
  overrideActive: boolean;
  overrideIntervalMinutes: number;
  startedAt: string;
  expiresAt: string;
  lastStartedAt: string;
  nextEligibleAt: string;
  serverNow: string;
}

/** A malformed or missing report never becomes a claim that normal polling is in force. */
export function readReviewPolling(value: unknown): ReviewPollingStatus {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("The invitation polling status is incomplete.");
  const row = value as Record<string, unknown>;
  const active = row.overrideActive;
  const interval = row.intervalMinutes;
  if (row.mayManage !== true || row.defaultIntervalMinutes !== 15 || typeof active !== "boolean" || typeof interval !== "number" || !Number.isInteger(interval) ||
      (active ? interval < 1 || interval > 14 || row.overrideIntervalMinutes !== interval : interval !== 15 || row.overrideIntervalMinutes !== 0)) {
    throw new Error("The invitation polling status is incomplete.");
  }
  for (const key of ["startedAt", "expiresAt", "lastStartedAt", "nextEligibleAt", "serverNow"] as const) {
    if (typeof row[key] !== "string" || (row[key] !== "" && !Number.isFinite(Date.parse(row[key])))) throw new Error("The invitation polling status is incomplete.");
  }
  if (!row.serverNow || (active && (!row.startedAt || !row.expiresAt))) throw new Error("The invitation polling status is incomplete.");
  return row as unknown as ReviewPollingStatus;
}

function whole(text: string, max: number): number | null {
  const n = Number(text.trim());
  return /^\d+$/.test(text.trim()) && Number.isSafeInteger(n) && n >= 1 && n <= max ? n : null;
}

const words = (error: unknown) => error instanceof Error ? error.message.replace(/^reviews: /, "") : String(error);
const moment = (timestamp: string) => new Date(timestamp).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });

/** The cluster capability keeps organization moderators out of this entry. The
 * status builtin independently checks operator authority before reading; the
 * form appears only after that server check succeeds, including for custom roles. */
export function ReviewPollingDetail({ children }: { children: ReactNode }) {
  const connection = useOsConnection();
  const session = useSessionIfPresent();
  if (!holds("read", "app:cluster/automations")) return <>{children}</>;
  return <ReviewPollingControls key={session?.access?.userId ?? ""} query={connection?.query ?? null}>{children}</ReviewPollingControls>;
}

/** The browser only reads and requests changes. No timer, local preference or
 * page close owns expiration. Every displayed cadence is the server's answer. */
export function ReviewPollingControls({ query, children }: { query: PollingQuery | null; children?: ReactNode }) {
  const [report, setReport] = useState<ReviewPollingStatus | null>(null);
  const [reading, setReading] = useState(true);
  const [readError, setReadError] = useState("");
  const [writeError, setWriteError] = useState("");
  const [busy, setBusy] = useState<"start" | "cancel" | "">("");
  const [interval, setInterval] = useState("1");
  const [duration, setDuration] = useState("300");
  const [cancelled, setCancelled] = useState(false);
  const readingRef = useRef(false);
  const writingRef = useRef(false);
  const generation = useRef(0);
  const controller = useRef<AbortController | null>(null);
  const alive = useRef(true);
  const statusLine = useRef<HTMLDivElement>(null);

  const refresh = useCallback(async () => {
    if (!query || readingRef.current || writingRef.current) return;
    const current = ++generation.current;
    const abort = new AbortController();
    controller.current = abort;
    readingRef.current = true;
    setReading(true);
    try {
      const result = await query.executeNamed("reviewsPollingStatus", "builtin reviewsPollingStatus()", { signal: abort.signal });
      const next = readReviewPolling(result.rows()[0]);
      if (alive.current && current === generation.current) {
        setReport(next);
        setReadError("");
        // A different operator may start and even finish a test between reads.
        // Our prior cancellation receipt cannot describe that later test.
        if (next.overrideActive || next.startedAt !== "" || next.expiresAt !== "") setCancelled(false);
      }
    } catch (error) {
      if (alive.current && current === generation.current && !abort.signal.aborted) { setReport(null); setReadError(words(error)); }
    } finally {
      if (current === generation.current) { readingRef.current = false; if (alive.current) setReading(false); }
    }
  }, [query]);

  useEffect(() => {
    alive.current = true;
    setReport(null);
    setReadError("");
    setWriteError("");
    setBusy("");
    setCancelled(false);
    writingRef.current = false;
    void refresh();
    return () => { alive.current = false; generation.current += 1; controller.current?.abort(); readingRef.current = false; };
  }, [refresh]);

  const minutes = whole(interval, 14);
  const durationMinutes = whole(duration, 1440);
  const problem = minutes === null ? "Enter a whole interval from 1 to 14 minutes." : durationMinutes === null ? "Enter a whole duration from 1 to 1,440 minutes (24 hours)." : "";

  async function change(action: "start" | "cancel") {
    if (!query || writingRef.current || !report || (action === "start" && (report.overrideActive || problem))) return;
    writingRef.current = true;
    const current = ++generation.current;
    controller.current?.abort();
    readingRef.current = false;
    setReading(false);
    setBusy(action);
    setWriteError("");
    const name = action === "start" ? "reviewsStartPollingOverride" : "reviewsCancelPollingOverride";
    const call = action === "start" ? `builtin ${name}(intervalMinutes: ${minutes}, durationMinutes: ${durationMinutes})` : `builtin ${name}()`;
    try {
      const result = await query.executeNamed(name, call);
      const next = readReviewPolling(result.rows()[0]);
      if (alive.current && current === generation.current) {
        setReport(next);
        setReadError("");
        setCancelled(action === "cancel" && !next.overrideActive);
        // The action disappears after a successful transition; keep keyboard
        // focus on the resulting status instead of a removed button.
        statusLine.current?.focus();
      }
    } catch (error) {
      if (alive.current && current === generation.current) setWriteError(`${words(error)} Check the current status before retrying.`);
    } finally {
      if (current === generation.current) {
        writingRef.current = false;
        if (alive.current) { setBusy(""); void refresh(); }
      }
    }
  }

  // Expired is derived from two server facts, never from the browser's clock.
  const expired = report && !report.overrideActive && report.expiresAt !== "" && Date.parse(report.expiresAt) <= Date.parse(report.serverNow);
  const state = busy === "start" ? "Starting test" : busy === "cancel" ? "Restoring 15 minutes" : !report ? "" : report.overrideActive ? "Test active" : cancelled ? "Test cancelled" : expired ? "Test expired" : "Normal polling";
  const acts: Act[] = report?.overrideActive
    ? [{ label: "Cancel test and restore 15 minutes", busy: busy === "cancel", onAct: () => void change("cancel") }]
    : report && !problem ? [{ label: "Start test", tone: "primary", busy: busy === "start", onAct: () => void change("start") }] : [];

  return <div className="os-review-polling">
    <AutoRefresh enabled={query !== null} busy={reading || busy !== ""} onRefresh={refresh} />
    <div className="os-review-polling-content">
      <Details><DetailsSection title="Invitation polling">
        <PageHelp title="Invitation polling"><p>The scheduler checks persisted polling state each minute. A full invitation scan runs only when the current interval allows it. Normal polling is every 15 minutes. Faster tests expire on the server, even after closing this page or restarting the service.</p><p>This control applies to all configured stores scanned by this automation. The store's eligibility delay remains separate. Faster polling does not change when an order becomes eligible, and it does not refresh displayed reviews.</p></PageHelp>
        {!query ? <Notice sentence="Connect to the cluster to read invitation polling." /> : readError ? <Notice tone="error" sentence={readError}><Button onClick={() => void refresh()}>Try again</Button></Notice> : !report ? <ContentSkeleton kind="form" label="Reading invitation polling" /> : <>
          <div ref={statusLine} tabIndex={-1} className="os-review-polling-status" aria-live="polite">Checks every {report.intervalMinutes} {report.intervalMinutes === 1 ? "minute" : "minutes"}.</div>
          {report.overrideActive ? <>
            <Caption>Returns to 15 minutes on <time dateTime={report.expiresAt}>{moment(report.expiresAt)}</time>.</Caption>
            <Caption>Cancel test restores 15-minute polling immediately. A scan already running may finish.</Caption>
          </> : <>
            <Caption>Temporarily check more often for a test. Returns to 15 minutes automatically.</Caption>
            <SettingRow label="Test interval (minutes)"><Input id="review-polling-interval" label="Test interval in minutes" value={interval} onChange={setInterval} disabled={busy !== ""} invalid={minutes === null} describedBy="review-polling-limits" /></SettingRow>
            <SettingRow label="Test duration (minutes)"><Input id="review-polling-duration" label="Test duration in minutes" value={duration} onChange={setDuration} disabled={busy !== ""} invalid={durationMinutes === null} describedBy="review-polling-limits" /></SettingRow>
            <p id="review-polling-limits" className="os-caption">Interval: 1–14 whole minutes. Duration: 1–1,440 whole minutes (24 hours maximum).</p>
            {problem ? <Notice tone="warn" sentence={problem} /> : null}
          </>}
          <Caption>Applies to this automation's configured stores. The wait after an order before asking is set separately in review settings.</Caption>
        </>}
        {writeError ? <Notice tone="error" sentence={writeError} /> : null}
      </DetailsSection></Details>
      {children}
    </div>
    <ActionBar state={state} tone={busy || (!report && reading) ? "busy" : report?.overrideActive ? "live" : "none"} acts={acts} live />
  </div>;
}
