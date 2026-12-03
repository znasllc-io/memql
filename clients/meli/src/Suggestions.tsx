import { problem, type MeliMessage } from "./problems";
import { useCallback, useEffect, useRef, useState } from "react";
import { Canvas, type CanvasView } from "./Canvas";
import type { Request } from "./data";
import { record } from "./scene";

export interface WorkSuggestion {
  id: string;
  title: string;
  reason: string;
  prompt: string;
  suggestedFor?: string;
}
interface SuggestionFeed {
  enabled: boolean;
  nextCheckAt: string;
  suggestions: WorkSuggestion[];
}
function readFeed(value: unknown): SuggestionFeed {
  if (
    !record(value) ||
    typeof value.enabled !== "boolean" ||
    typeof value.nextCheckAt !== "string" ||
    !Number.isFinite(Date.parse(value.nextCheckAt)) ||
    !Array.isArray(value.suggestions)
  )
    throw Error("Meli could not read your work suggestions.");
  const suggestions = value.suggestions.map((s) => {
    if (
      !record(s) ||
      typeof s.id !== "string" ||
      !s.id ||
      typeof s.title !== "string" ||
      typeof s.prompt !== "string" ||
      typeof s.reason !== "string"
    )
      throw Error("Meli received an incomplete work suggestion.");
    return {
      id: s.id,
      title: s.title,
      reason: s.reason,
      prompt: s.prompt,
      ...(typeof s.suggestedFor === "string" &&
      Number.isFinite(Date.parse(s.suggestedFor))
        ? { suggestedFor: s.suggestedFor }
        : {}),
    };
  });
  return {
    enabled: value.enabled,
    nextCheckAt: value.nextCheckAt,
    suggestions,
  };
}

export async function suggestionRequestId(id: string) {
  const bytes = new Uint8Array(
    await crypto.subtle.digest(
      "SHA-256",
      new TextEncoder().encode("meli-work-suggestion/" + id),
    ),
  );
  bytes[6] = (bytes[6]! & 15) | 0x80;
  bytes[8] = (bytes[8]! & 63) | 0x80;
  const hex = Array.from(bytes.slice(0, 16), (b) =>
    b.toString(16).padStart(2, "0"),
  ).join("");
  return [
    hex.slice(0, 8),
    hex.slice(8, 12),
    hex.slice(12, 16),
    hex.slice(16, 20),
    hex.slice(20),
  ].join("-");
}

export function useWorkSuggestions(request: Request, active: boolean) {
  const [feed, setFeed] = useState<SuggestionFeed | null>(null);
  const [error, setError] = useState<MeliMessage>("");
  const [pending, lock] = useState(false);
  const [refresh, rerun] = useState(0);
  const cache = useRef<SuggestionFeed | null>(null);
  const alive = useRef(true);
  const generation = useRef(0);
  const mutations = useRef(0);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    if (!active) return;
    const ctrl = new AbortController();
    let timer = 0,
      reading = false;
    const schedule = (ms: number) => {
      clearTimeout(timer);
      timer = window.setTimeout(
        () => void load(),
        Math.min(2147483647, Math.max(ms, 1000)),
      );
    };
    async function load() {
      if (reading || document.hidden || ctrl.signal.aborted) return;
      if (mutations.current) {
        schedule(1000);
        return;
      }
      const expires = cache.current ? Date.parse(cache.current.nextCheckAt) : 0;
      if (expires > Date.now()) {
        schedule(expires - Date.now());
        return;
      }
      const revision = generation.current;
      reading = true;
      try {
        const next = readFeed(
          await request("/meli/suggestions", "GET", undefined, ctrl.signal),
        );
        if (ctrl.signal.aborted || revision !== generation.current) return;
        cache.current = next;
        setFeed(next);
        setError("");
        schedule(Math.max(60000, Date.parse(next.nextCheckAt) - Date.now()));
      } catch (e) {
        if (!ctrl.signal.aborted && revision === generation.current) {
          setError(problem(e, "Meli couldn’t load your suggestions."));
          schedule(60000);
        }
      } finally {
        reading = false;
      }
    }
    const visible = () => {
      if (document.hidden) clearTimeout(timer);
      else void load();
    };
    void load();
    document.addEventListener("visibilitychange", visible);
    return () => {
      ctrl.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", visible);
    };
  }, [request, active, refresh]);
  const update = useCallback(
    async (
      id: string,
      action: "dismiss" | "used" | "preferences",
      enabled?: boolean,
    ) => {
      if (action !== "used" && mutations.current) return;
      if (!alive.current) return;
      generation.current++;
      mutations.current++;
      lock(true);
      try {
        await request(
          action === "preferences"
            ? "/meli/suggestions/preferences"
            : "/meli/suggestions/" + encodeURIComponent(id) + "/" + action,
          action === "preferences" ? "PATCH" : "POST",
          action === "preferences" ? { enabled } : undefined,
        );
        if (!alive.current) return;
        const old = cache.current;
        if (old) {
          const next = {
            ...old,
            enabled: enabled ?? old.enabled,
            suggestions:
              enabled === false
                ? []
                : old.suggestions.filter((s) => s.id !== id),
          };
          cache.current = action === "preferences" ? null : next;
          setFeed(next);
        }
        setError("");
      } catch (e) {
        if (alive.current)
          setError(problem(e, "Meli couldn’t save your preference."));
      } finally {
        mutations.current--;
        if (alive.current && !mutations.current) {
          lock(false);
          rerun((n) => n + 1);
        }
      }
    },
    [request],
  );
  return {
    feed,
    error,
    pending,
    update,
    used: (id: string) => update(id, "used"),
    retry: () => {
      cache.current = null;
      rerun((n) => n + 1);
    },
  };
}

export function SuggestedWork({
  view,
  store,
  selection,
  open,
  start,
  schedule,
  canWork,
}: {
  view: CanvasView;
  store: ReturnType<typeof useWorkSuggestions>;
  selection?: string;
  open: (id: string) => void;
  start: (s: WorkSuggestion) => Promise<void>;
  schedule?: (s: WorkSuggestion) => void;
  canWork: boolean;
}) {
  const item = store.feed?.suggestions.find((s) => s.id === selection);
  const [starting, setStarting] = useState(false),
    startingRef = useRef(false);
  const [error, report] = useState<MeliMessage>("");
  async function work(s: WorkSuggestion) {
    if (startingRef.current) return;
    startingRef.current = true;
    setStarting(true);
    report("");
    try {
      await start(s);
    } catch (e) {
      report(problem(e, "Meli couldn’t start this work."));
    } finally {
      startingRef.current = false;
      setStarting(false);
    }
  }
  const actions = item
    ? [
        {
          label: "Work now",
          invoke: () => void work(item),
          disabled: !canWork || starting || store.pending,
        },
        ...(schedule
          ? [
              {
                label: "Schedule",
                invoke: () => schedule(item),
                disabled: starting || store.pending,
              },
            ]
          : []),
        {
          label: "Dismiss",
          invoke: () => void store.update(item.id, "dismiss"),
          disabled: starting || store.pending,
        },
      ]
    : store.feed
      ? [
          {
            label: store.feed.enabled
              ? "Pause suggestions"
              : "Resume suggestions",
            disabled: store.pending,
            invoke: () =>
              void store.update("", "preferences", !store.feed!.enabled),
          },
        ]
      : [];
  if (store.error)
    actions.push({
      label: "Retry",
      invoke: store.retry,
      disabled: store.pending,
    });
  return (
    <Canvas
      view={{
        ...view,
        heading: item?.title ?? "Suggested work",
        trail: item ? "Suggested work" : view.trail,
        subtitle:
          item?.reason ??
          (!store.feed
            ? store.error
              ? undefined
              : "Checking for suggestions…"
            : !store.feed.enabled
              ? "Suggestions are paused."
              : store.feed.suggestions.length
                ? undefined
                : "No suggestions right now."),
        ask: undefined,
        voice: undefined,
        actions,
        entries: item
          ? [
              { title: item.prompt, kind: "answer" },
              ...(item.suggestedFor
                ? [
                    {
                      title: "Suggested time",
                      detail: new Date(item.suggestedFor).toLocaleString(),
                    },
                  ]
                : []),
            ]
          : (store.feed?.suggestions.map((s) => ({
              title: s.title,
              detail: s.reason,
              action: () => open(s.id),
            })) ?? []),
        message: error || store.error || view.message,
      }}
    />
  );
}
