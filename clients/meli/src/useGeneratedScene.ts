import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
} from "react";
import type { CanvasPosition } from "./navigation";
import { flushSync } from "react-dom";
import { fetchScene, type Request } from "./data";
import type { Action } from "./Canvas";
import type { ChoiceDeck } from "./choiceDeck";
import { VisualHistory, type VisualRevision } from "./visualHistory";
import { failureRecovery, LayoutRequestHint, remainingWait, useRecoveryCountdown } from "./generationRecovery";

import {
  messageText,
  problem,
  temporaryFailure,
  type MeliFailure,
  type MeliMessage,
} from "./problems";
import {
  compose,
  record,
  sceneSignature,
  checkedScene,
  type Content,
  type Data,
  type Scene,
} from "./scene";
import {
  feedbackName,
  generationContext,
  generatedScene,
  sceneEquals,
  type FeedbackAction,
  type UtilityCapabilities,
} from "./visualFeedback";

// The verified API client belongs to one signed-in Meli. The same UTC budget
// covers its utility and result views. A completed receipt may still be replayed.
const knownDailyLimit = new WeakMap<Request, LayoutRequestHint>();

export function useGeneratedScene(
  request: Request,
  scope: string,
  schema: Data,
  model: Content,
  {
    choices = false,
    enabled = true,
    resetOn,
    capabilities,
    previousDeckScope,
    position,
    historyPosition,
    historyOwner = "original",
    workGoalId,
    directory,
    rememberSearch = false,
    searchTurn = 0,
    reportNotice,
    authorityKey,
    start,
  }: {
    searchTurn?: number;
    reportNotice?: (failure: MeliFailure) => void;
    rememberSearch?: boolean;
    historyOwner?: string;
    workGoalId?: string;
    directory?: { goal: string; surface: "settings" | "apps" };
    authorityKey?: string;
    start?: number;
    choices?: boolean;
    enabled?: boolean;
    resetOn?: object;
    capabilities?: UtilityCapabilities;
    previousDeckScope?: string;
    position?: Pick<CanvasPosition, "resultOffset">;
    historyPosition?: CanvasPosition;
  } = {},
) {
  const signature = sceneSignature(scope, schema, model);
  const initial = useMemo(() => compose(model, [], model.proposed), [model]);
  const history = useMemo(() => {
    const stored = historyPosition?.visuals;
    if (stored?.request === request && stored.scope === scope && stored.authority === authorityKey)
      return stored.history;
    const history = new VisualHistory();
    if (historyPosition) historyPosition.visuals = { request, scope, authority: authorityKey, history };
    return history;
  }, [request, scope, resetOn, position, historyPosition, authorityKey]);
  const currentSignature = useRef(signature);
  currentSignature.current = signature;
  const [, repaint] = useReducer((n: number) => n + 1, 0);
  const [cached, show] = useState(initial),
    [saved, save] = useState<{
      key: string;
      signature: string;
      rejected: Scene[];
      liked: Scene[];
      starred: Scene | null;
    } | null>(null);
  useLayoutEffect(() => {
    if (history.checkShape(historyOwner, signature)) repaint();
  }, [history, historyOwner, signature]);
  useLayoutEffect(() => {
    if (rememberSearch && saved?.signature === signature && cached)
      history.remember(historyOwner, signature, cached, start ?? 0);
  }, [history, historyOwner, rememberSearch, signature, saved, cached, start]);
  const ready = saved?.signature === signature;
  const spec = history.scene(historyOwner, ready ? cached : initial);
  const activeRevision = history.selected(historyOwner);
  const isDefault = !!(
    spec &&
    saved?.starred &&
    sceneEquals(spec, saved.starred)
  );
  const isLiked = !!spec && !!saved?.liked.some((s) => sceneEquals(spec, s));
  const isDisliked =
    !!spec && !!saved?.rejected.some((s) => sceneEquals(spec, s));
  const [page, updatePage] = useState(position?.resultOffset ?? 0),
    [note, notify] = useState<MeliMessage>(""),
    [failure, explain] = useState<MeliMessage>(""),
    [busy, lock] = useState(false);
  const setPage = useCallback(
    (offset: number) => {
      if (position) position.resultOffset = offset;
      updatePage(offset);
    },
    [position],
  );
  const [command, edit] = useState<{
    action: FeedbackAction;
    id: number;
  } | null>(null);
  const token = useRef(0),
    pending = useRef<AbortController | null>(null);
  const feedbackJob = useRef<{
    revision: VisualRevision;
    stored?: Scene;
  } | null>(null);
  const [loadAttempt, reload] = useReducer(n => n + 1, 0);
  const [opening, setOpening] = useState<ChoiceDeck["progress"]>();
  const [openRecovery, setOpenRecovery] = useState<ReturnType<typeof failureRecovery>>();
  const defaultOpen = historyPosition?.visualDefaultOpen;
  useEffect(() => {
    const ctrl = new AbortController();
    setOpening(undefined);
    setOpenRecovery(undefined);
    show(initial);
    save(null);
    setPage(position?.resultOffset ?? 0);
    notify("");
    explain("");
    edit(null);
    lock(!!pending.current);
    let retryable = false;
    function load() {
      retryable = false;
      fetchScene(request, scope, schema, model, ctrl.signal, previousDeckScope, workGoalId ? {
        workGoalId, context: generationContext(model, choices, capabilities),
        generating: () => setOpening({ id: "initial", state:"loading", message:"Codex is designing your layout…" }),
      } : undefined)
        .then((result) => {
          if (!ctrl.signal.aborted) {
            setOpening(undefined);
            if (defaultOpen?.pending && result.spec) {
              history.openDefault(historyOwner, signature, result.spec);
              defaultOpen.pending = false;
            }
            show(result.spec);
            save({ ...result, signature });
            notify("");
          }
        })
        .catch((e) => {
          if (!ctrl.signal.aborted) {
            const issue = problem(e, "Meli couldn’t load your visual preferences.");
            if (workGoalId) {
              if (e instanceof LayoutRequestHint && e.dailyLimit && e.recovery.kind === "retryAfter")
                knownDailyLimit.set(request, e);
              setOpening({ id: "initial", state: "error", message: messageText(issue) });
              setOpenRecovery(failureRecovery(e));
            } else {
              retryable = temporaryFailure(e);
              notify(issue);
            }
          }
        });
    }
    const retry = () => {
      if (retryable) load();
    };
    if (enabled) {
      load();
      window.addEventListener("focus", retry);
      window.addEventListener("online", retry);
    }
    return () => {
      window.removeEventListener("focus", retry);
      window.removeEventListener("online", retry);
      ctrl.abort();
    };
    // Only the authorized request and the data-free shape identify a preference.
    // Changing the selected option, its current value or page must keep an open command.
  }, [
    request,
    signature,
    enabled,
    resetOn,
    previousDeckScope,
    workGoalId,
    loadAttempt,
    defaultOpen,
    position,
    setPage,
    history,
  ]);
  const groupKey = directory && ready ? saved.key : undefined;
  const goal = directory?.goal;
  const surface = directory?.surface;
  useEffect(() => {
    if (!goal || !surface || !groupKey || !cached) return;
    const ctrl = new AbortController();
    const params = new URLSearchParams({ goal, surface, group: historyOwner });
    void request("/meli/scenes/" + groupKey + "/session-layouts?" + params, "GET", undefined, ctrl.signal).then(raw => {
      if (ctrl.signal.aborted || !Array.isArray(raw)) return;
      const stops = raw.flatMap(row => {
        if (!record(row) || typeof row.id !== "string") return [];
        const previous = checkedScene(row.previous, model.fields, model.segmented);
        const result = checkedScene(row.result, model.fields, model.segmented);
        return previous && result ? [{ id: row.id, previous, result }] : [];
      });
      if (history.restore(historyOwner, signature, cached, stops)) repaint();
    }).catch(error => {
      if (!ctrl.signal.aborted) notify(problem(error, "Meli couldn’t load the earlier layouts for this session."));
    });
    return () => ctrl.abort();
  }, [request, groupKey, goal, surface, historyOwner, history, signature, cached]);
  // An in-flight revision belongs to its authorized history. Following a
  // directory action can select a different preference shape on the same rail.
  useEffect(() => () => {
    pending.current?.abort();
    const job = feedbackJob.current;
    if (job?.revision.progress?.state === "loading") {
      if (job.stored) {
        job.revision.scene = job.stored;
        job.revision.progress = undefined;
      } else {
        job.revision.progress = {
          id: job.revision.id,
          state: "error",
          message: "This layout request was interrupted.",
        };
        job.revision.recovery = { kind: "retry" };
      }
    }
    feedbackJob.current = null;
    pending.current = null;
  }, [history]);
  function begin(action: FeedbackAction) {
    if (!spec || !saved || !ready || pending.current) return;
    flushSync(() => {
      explain("");
      notify("");
      edit({ id: ++token.current, action });
    });
  }
  function closeCommand() {
    if (!command) return;
    const label = feedbackName[command.action] + " visual";
    edit(null);
    explain("");
    requestAnimationFrame(() => {
      if (document.querySelector("input[data-command]")) return;
      const control = document.querySelector<HTMLButtonElement>('button[aria-label="' + label + '"]')
        ?? document.querySelector<HTMLButtonElement>("[data-feedback-disclosure]");
      control?.focus({ preventScroll: true });
    });
  }
  async function regenerate(noteText: string, retry?: VisualRevision) {
    if (!spec || !saved || !ready || pending.current) return;
    if (retry && (retry !== activeRevision || !retry.recovery || remainingWait(retry.recovery) > 0)) return;
    const previousRecovery = retry?.recovery;
    const revision =
      retry ??
      history.add(
        historyOwner,
        signature,
        spec,
        start ?? page,
        noteText,
        searchTurn,
      );
    if (previousRecovery?.kind === "newAttempt") revision.requestId = crypto.randomUUID();
    const limit = knownDailyLimit.get(request);
    if (limit && remainingWait(limit.recovery) <= 0) knownDailyLimit.delete(request);
    else if (limit && (!retry || previousRecovery?.kind === "newAttempt")) {
      revision.recovery = limit.recovery;
      revision.progress = { id: revision.id, state: "error", message: limit.message };
      edit(null);
      repaint();
      return;
    }
    const ctrl = new AbortController();
    pending.current = ctrl;
    feedbackJob.current = { revision };
    revision.recovery = undefined;
    const began = performance.now();
    const progress = (state: "loading" | "error", message: string) => {
      revision.progress = { id: revision.id, state, message };
      repaint();
    };
    flushSync(() => {
      lock(true);
      edit(null);
      explain("");
      notify("");
      repaint();
    });
    try {
      progress("loading", "Codex is designing your layout…");
      const result = await request(
        "/meli/scenes/" + saved.key + "/regenerate",
        "POST",
        {
          requestId: revision.requestId,
          ...(directory && { directory: { ...directory, group: historyOwner, id: revision.id.slice((historyOwner + "/layout-").length) } }),
          provider: "codex",
          scene: spec,
          instruction: noteText,
          context: generationContext(model, choices, capabilities),
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      const next = generatedScene(
        record(result) && result.scene,
        spec,
        model,
        choices,
        capabilities,
        saved.rejected,
      );
      if (!next) {
        revision.recovery = { kind: "revise" };
        progress(
          "error",
          "The proposed layout doesn’t fit this view. You can revise your request.",
        );
        return;
      }
      feedbackJob.current!.stored = next;
      // Persist immediately. Let the entry turn settle before revealing a fast
      // result. Reduced motion has no dwell.
      progress("loading", "Opening your layout…");
      const delay = window.matchMedia?.("(prefers-reduced-motion: reduce)")
        .matches
        ? 0
        : 680 - (performance.now() - began);
      if (delay > 0)
        await new Promise<void>((resolve) => {
          const finish = () => {
            clearTimeout(timer);
            ctrl.signal.removeEventListener("abort", finish);
            resolve();
          };
          const timer = setTimeout(finish, delay);
          ctrl.signal.addEventListener("abort", finish, { once: true });
        });
      if (ctrl.signal.aborted) return;
      revision.scene = next;
      revision.progress = undefined;
      if (currentSignature.current === signature) show(saved.starred ?? saved.liked[0] ?? next);
      repaint();
    } catch (e) {
      if (!ctrl.signal.aborted) {
        const error = problem(e, "Meli couldn’t reach Codex to generate this layout.");
        revision.recovery = failureRecovery(e);
        if (e instanceof LayoutRequestHint && e.dailyLimit && e.recovery.kind === "retryAfter")
          knownDailyLimit.set(request, e);
        progress("error", messageText(error));
        if (typeof error !== "string") reportNotice?.(error);
      }
    } finally {
      if (pending.current === ctrl) {
        pending.current = null;
        feedbackJob.current = null;
        lock(false);
      }
    }
  }

  async function vote(
    action: "like" | "dislike" | "default",
    reason = "",
  ) {
    if (!spec || !saved || !ready || pending.current) return;
    const ctrl = new AbortController();
    pending.current = ctrl;
    lock(true);
    explain("");
    try {
      await request(
        "/meli/scenes/" + saved.key + "/feedback",
        "POST",
        {
          scene: spec,
          action,
          ...(reason.trim() ? { reason: reason.trim() } : {}),
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      if (currentSignature.current !== signature) return;
      const other = (s: Scene) => !sceneEquals(s, spec);
      const liked = action === "like" ? [spec, ...saved.liked.filter(other)] :
        action === "dislike" ? saved.liked.filter(other) : saved.liked;
      const rejected = action === "dislike" ? [spec, ...saved.rejected.filter(other)] :
        action === "like" ? saved.rejected.filter(other) : saved.rejected;
      save({ ...saved, liked, rejected, starred: action === "default" ? spec : saved.starred });
      if (action === "default") show(spec);
      if (command) closeCommand();
    } catch (e) {
      if (!ctrl.signal.aborted)
        explain(problem(e, "Meli couldn’t save your visual preference."));
    } finally {
      if (pending.current === ctrl) {
        pending.current = null;
        lock(false);
      }
    }
  }
  async function submit(noteText: string) {
    if (!command) return;
    if (command.action === "regenerate") return regenerate(noteText);
    return vote(command.action, noteText);
  }
  const recovery = activeRevision?.progress?.state === "error" ? activeRevision.recovery : undefined;
  const duration = useRecoveryCountdown(recovery);
  const openingWait = useRecoveryCountdown(openRecovery);
  const recoveryActions: Action[] = [];
  if (recovery?.kind === "revise") {
    recoveryActions.push({ label: "Revise request", invoke: () => begin("regenerate") });
  } else if (activeRevision && recovery && recovery.kind !== "none") {
    recoveryActions.push({
      label: "Try again",
      detailLabel: duration,
      description: duration ? "Available in " + duration : undefined,
      disabled: !!duration || !ready || busy,
      invoke: () => void regenerate(activeRevision.note, activeRevision),
    });
  }
  const disabled =
    !enabled || !ready || !spec || busy || !!activeRevision?.progress;
  const actions: Action[] = (["like", "dislike", "regenerate"] as const).map(
    (action) => ({
      label: feedbackName[action] + " visual",
      glyph: action,
      disabled,
      ...(action === "regenerate"
        ? { description: "Generate a layout with Codex on Fleet" }
        : { pressed: action === "like" ? isLiked : isDisliked }),
      invoke: () => begin(action),
    }),
  );
  actions.unshift({
    label: isDefault ? "Default layout" : "Set as default",
    glyph: "bookmark",
    pressed: isDefault,
    disabled,
    description: "Use this layout when opening this view",
    invoke: () => { if (!isDefault) void vote("default"); },
  });
  return {
    spec,
    cached,
    progress: opening ?? activeRevision?.progress,
    hasRevisions: history.hasRevisions(historyOwner),
    withHistory: (deck: ChoiceDeck): ChoiceDeck => opening ? {
      ...deck, sections: undefined, choices: {layout: "stack", items: []}, progress: opening, start: 0,
      controls: opening.state === "error" && openRecovery?.kind !== "none" ? [{
        label: "Try again", detailLabel: openingWait, description: openingWait ? "Available in " + openingWait : undefined,
        disabled: !!openingWait, invoke: reload,
      }] : [], onPages: undefined,
    } : history.deck(
        deck,
        historyOwner,
        authorityKey ?? signature,
        () => {
          edit(null);
          explain("");
          repaint();
        },
        recoveryActions,
      ),
    groupId: activeRevision?.id ?? historyOwner,
    ready,
    page,
    setPage,
    actions,
    command: command
      ? {
          id: command.id,
          label: feedbackName[command.action],
          busy,
          placeholder:
            command.action === "regenerate"
              ? "Describe the layout for Codex…"
              : command.action === "like"
                ? "What do you like? (optional)"
                : "What could be better? (optional)",
          submit,
          cancel: closeCommand,
        }
      : undefined,
    message: failure || note,
    guidance: typeof failure === "string" ? failure : "",
  };
}
