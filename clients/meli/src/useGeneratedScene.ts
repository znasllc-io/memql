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
import { observeLayoutAction, observeLayoutAsk, type LayoutAction } from "./layoutUsage";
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
export const defaultLayoutRequest = "Give this view a fresh, different layout that fits the same content.";

function asksForLayout(text: string, choices: boolean) {
  const words = text.trim().replace(/[.!?]+$/, "").replace(/\s+/g, " ")
    .replace(/^(?:please )?(?:(?:can|could|would) you )?(?:please )?/i, "");
  if (choices && /^(?:(?:show|hide|remove|drop|use|omit|add) (?:the )?|no |without )/i.test(words)) {
    if (/\b(?:icon[ -]only (?:segments?|toggles?|buttons?|options?)|icons? instead of labels?|icons? (?:in|on) (?:the|this) (?:toggle|segmented control))\b/i.test(words)) return true;
    if (/\b(?:selection (?:circles?|markers?|indicators?)|check[ -]?marks?|checkboxes|row dividers?|horizontal dividers?)(?:$| (?:on|in|for|between) (?:these|the|this) (?:cards?|list|rows?|choices?|toggle|buttons?|options?)$)/i.test(words)) return true;
  }
  // A current-view imperative stays scoped to the preview assessor, including
  // any trailing instructions. A request for a different view of other data
  // belongs to ordinary Ask.
  return /^(?:regenerate|redesign|restyle|rearrange|change|switch) (?:this|the current|my current) (?:view|layout)\b/i.test(words)
    || /^(?:give|show) me (?:a (?:fresh|new|different)|another) (?:view|layout)(?:$| please$| (?:as|in|using|with|and)\b| (?:for|of) (?:this|the current) (?:view|screen|data|content)\b)/i.test(words)
    || /^give this view a (?:fresh,? |different |new )+layout\b/i.test(words);
}

function followsLayout(text: string, awaitingReply: boolean) {
  const words = text.trim().toLowerCase().replace(/^(?:please )?(?:(?:can|could|would) you )?(?:please )?/, "");
  // "Use a grid" is meaningful on a generated result. While discussing a
  // proposal, short contextual answers also belong to its free assessment.
  // Independently addressed work still goes through the regular composer.
  if (/^(?:find|look up|search|send|email|message|draft|summarize|schedule|book|write|remind|connect|disconnect|open|run|fetch|analyze|plan|go to|start (?:a )?(?:new )?(?:task|work)|tell me a joke)\b/.test(words)) return false;
  if (/^(?:list|show|change|update|delete|set|edit|create|make|use|compare|help me with) (?:my|our)\b/.test(words)) return false;
  if (/\b(?:layout|spacing|grid|cards|tiles|columns|rows|list view|list layout|segmented|dividers|check[ -]?marks?|selection (?:circles?|markers?)|icon[ -]only|text[ -]only|choice icons?|padding|roomier|denser|tighter|compact|more space|a list)\b/.test(words)) return true;
  if (!awaitingReply) return false;
  if (/^(?:what|why|how|who|where|when|is|are)\b/.test(words)) {
    return /^(?:what else|how about|why[?!.]?$)|\b(?:this|that|these|those|it|them|you mean)\b/.test(words);
  }
  return !/^(?:compare|calculate|tell me|help me|create (?:a |an )?(?:task|project|report)|give me (?:a |an )?(?:report|summary))\b/.test(words);
}

const knownDailyLimit = new WeakMap<Request, LayoutRequestHint>();

export interface EditorDraft {
  /** Display-safe descriptions of the differences from the saved values. */
  changes: readonly string[];
  close: (save: boolean) => void;
}

function sameChanges(changes: readonly string[], draft?: EditorDraft) {
  return !!draft && draft.changes.length === changes.length && changes.every((change, i) => change === draft.changes[i]);
}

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
    discardReview,
  }: {
    discardReview?: EditorDraft;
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
  const activeHistory = useRef<VisualHistory | null>(history);
  useLayoutEffect(() => {
    activeHistory.current = history;
    return () => { activeHistory.current = null; };
  }, [history]);
  const currentSignature = useRef(signature);
  currentSignature.current = signature;
  const [, repaint] = useReducer((n: number) => n + 1, 0);
  const draft = useRef(discardReview);
  draft.current = discardReview;
  const review = history.discardReview(historyOwner);
  useLayoutEffect(() => () => {
    const review = history.discardReview(historyOwner);
    if (review) history.endDiscardReview(review);
  }, [history, historyOwner, signature]);
  useLayoutEffect(() => {
    if (review && !sameChanges(review.changes, discardReview) && history.endDiscardReview(review, searchTurn)) repaint();
  }, [history, review, discardReview, searchTurn]);
  const [cached, show] = useState(initial),
    [saved, save] = useState<{
      key: string;
      signature: string;
      versions: Scene[];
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
  const conversation = review ? undefined : history.conversation(historyOwner);
  const activeRevision = review ? undefined : conversation?.progress ? conversation : history.selected(historyOwner);
  const owner = useRef(historyOwner);
  owner.current = historyOwner;
  const currentSearchTurn = useRef(searchTurn);
  currentSearchTurn.current = searchTurn;
  const shapeKey = ready ? saved.key : undefined;
  const presentation = spec?.parts?.[0]?.type;
  const observe = useCallback((action: LayoutAction) => {
    if (shapeKey && activeHistory.current === history && owner.current === historyOwner && currentSignature.current === signature)
      observeLayoutAction(request, shapeKey, action, presentation);
  }, [shapeKey, request, presentation, history, historyOwner, signature]);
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
    initialValue?: string;
  } | null>(null);
  const token = useRef(0),
    pending = useRef<AbortController | null>(null);
  const feedbackJob = useRef<{
    revision: VisualRevision;
    owner: string;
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
        generating: () => setOpening({ id: "initial", state:"loading", message:"Kimi Code is designing your layout…" }),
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
  const [historyRead, refreshHistory] = useReducer(n => n + 1, 0);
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
        const instruction = typeof row.instruction === "string" && row.instruction.trim() ? row.instruction : undefined;
        if (!previous || (row.result != null && !result) || (!result && !instruction)) return [];
        const reply = typeof row.reply === "string" ? row.reply.trim() : undefined;
        const eligible = typeof row.eligible === "boolean" ? row.eligible : undefined;
        return [{ id: row.id, previous, result: result ?? undefined, instruction, eligible, reply,
          segmentId:typeof row.segmentId === "string" ? row.segmentId : undefined,
          threadId:typeof row.threadId === "string" ? row.threadId : undefined, superseded:row.superseded === true,
          canceled: row.canceled === true, confirmed: row.confirmed === true, retryable: row.retryable === true }];
      });
      if (history.restore(historyOwner, signature, cached, stops)) repaint();
    }).catch(error => {
      if (!ctrl.signal.aborted) notify(problem(error, "Meli couldn’t load the earlier layouts for this session."));
    });
    return () => ctrl.abort();
  }, [request, groupKey, goal, surface, historyOwner, history, signature, cached, historyRead]);
  // An in-flight revision belongs to its authorized history. Following a
  // directory action can select a different preference shape on the same rail.
  useEffect(() => () => {
    pending.current?.abort();
    const job = feedbackJob.current;
    if (job?.revision.progress?.state === "loading") {
      if (job.stored) {
        history.complete(job.owner, job.revision, job.stored);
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
  function begin(action: FeedbackAction, initialValue?: string) {
    if (!spec || !saved || !ready || pending.current || history.discardReview(historyOwner)) return;
    flushSync(() => {
      explain("");
      notify("");
      edit({ id: ++token.current, action, initialValue });
    });
  }
  function closeCommand() {
    if (!command) return;
    token.current++;
    const label = feedbackName[command.action] + " visual";
    edit(null);
    explain("");
    requestAnimationFrame(() => {
      if (document.querySelector("input[data-command]")) return;
      const control = document.querySelector<HTMLButtonElement>('button[aria-label="' + label + '"]:not(:disabled)')
        ?? document.querySelector<HTMLButtonElement>("[data-feedback-disclosure]");
      control?.focus({ preventScroll: true });
    });
  }
  async function draftLayout(text: string) {
    if (!spec || !saved || !ready || pending.current || activeHistory.current !== history || owner.current !== historyOwner || currentSignature.current !== signature) {
      notify("Wait for this view to finish loading before requesting a layout.");
      return;
    }
    const {revision, link, from} = history.add(historyOwner, signature, spec, start ?? page, text.trim() || defaultLayoutRequest, searchTurn);
    const ctrl = new AbortController();
    pending.current = ctrl;
    flushSync(() => {
      edit(null);
      explain("");
      notify("");
      lock(true);
      repaint();
    });
    try {
      const result = await request("/meli/scenes/" + saved.key + "/preview", "POST", {
        instruction: revision.note, context: generationContext(model, choices, capabilities), scene: spec,
        ...(directory ? { directory: { ...directory, group: historyOwner, id: revision.requestId, ...link } } : {eventId: revision.requestId}),
      }, ctrl.signal);
      ctrl.signal.throwIfAborted();
      if (!record(result) || result.instruction !== revision.note || typeof result.eligible !== "boolean"
          || typeof result.reply !== "string" || (!result.eligible && !result.reply.trim()) || (result.id !== undefined && result.id !== revision.requestId))
        throw new Error("Invalid layout preview");
      const completed = result.result == null ? null : checkedScene(result.result, model.fields, model.segmented);
      if (result.result != null && !completed) throw new Error("Invalid completed layout");
      history.restore(historyOwner, signature, spec, [{id:revision.requestId, previous:spec, instruction:revision.note,
        eligible:result.eligible, reply:result.reply.trim(), result:completed ?? undefined,
        segmentId:typeof result.segmentId === "string" ? result.segmentId : undefined,
        threadId:typeof result.threadId === "string" ? result.threadId : undefined, superseded:result.superseded === true,
        confirmed: result.confirmed === true, canceled: result.canceled === true, retryable: result.retryable === true}]);
    } catch (e) {
      if (!ctrl.signal.aborted && directory && record(e) && e.status === 409) {
        const active = history.discard(historyOwner, revision, from);
        if (activeHistory.current === history && owner.current === historyOwner && currentSignature.current === signature) {
          refreshHistory();
          if (active) {
            edit({id:++token.current, action:"regenerate", initialValue:revision.note});
            notify("This conversation changed. Review your reply before sending it again.");
          }
        }
        return;
      }
      if (!ctrl.signal.aborted && revision.conversation) {
        const issue = problem(e, "Meli couldn’t check your layout request.");
        revision.conversation.checkError = messageText(issue);
        if (activeHistory.current === history && owner.current === historyOwner && currentSignature.current === signature) {
          if (typeof issue !== "string") reportNotice?.(issue);
          repaint();
        }
      }
    } finally {
      if (pending.current === ctrl) {
        pending.current = null;
        lock(false);
      }
    }
  }
  async function cancelProposal(revision: VisualRevision) {
    const exchange = revision.conversation;
    if (!shapeKey || !exchange || exchange.confirmed || exchange.status || exchange.eligible === undefined ||
        pending.current || activeHistory.current !== history || owner.current !== historyOwner ||
        currentSignature.current !== signature || history.conversation(historyOwner) !== revision) return;
    const ctrl = new AbortController();
    pending.current = ctrl;
    exchange.cancelFailed = false;
    lock(true);
    try {
      if (directory) await request("/meli/scenes/" + shapeKey + "/cancel", "POST", {
        directory: { ...directory, group: historyOwner, id: revision.requestId },
      }, ctrl.signal);
      if (ctrl.signal.aborted) return;
      exchange.status = "canceled";
      observeLayoutAction(request, shapeKey, "cancel", undefined, revision.requestId);
    } catch (e) {
      if (ctrl.signal.aborted) return;
      if (record(e) && e.status === 409) {
        // A concurrent confirm or a stale binding can cause a conflict.
        // Re-read the verified stop before allowing another action.
        exchange.status = "unavailable";
        refreshHistory();
      } else {
        exchange.cancelFailed = true;
      }
    } finally {
      if (pending.current === ctrl) {
        pending.current = null;
        lock(false);
        repaint();
      }
    }
  }
  async function generate(revision: VisualRevision, retry = false) {
    if (!saved || !ready || pending.current || activeHistory.current !== history || owner.current !== historyOwner || currentSignature.current !== signature) return;
    if (retry) {
      if (history.conversation(historyOwner) !== revision || !revision.recovery || remainingWait(revision.recovery) > 0) return;
    } else if (history.conversation(historyOwner) !== revision || revision.conversation?.confirmed) return;
    const ctrl = new AbortController();
    pending.current = ctrl;
    const previousRecovery = revision.recovery;
    if (!retry && !history.confirm(historyOwner, revision)) {
      pending.current = null;
      return;
    }
    const source = revision.previous;
    if (previousRecovery?.kind === "newAttempt") revision.requestId = crypto.randomUUID();
    const limit = knownDailyLimit.get(request);
    if (limit && remainingWait(limit.recovery) <= 0) knownDailyLimit.delete(request);
    else if (limit && (!retry || previousRecovery?.kind === "newAttempt")) {
      revision.recovery = limit.recovery;
      revision.progress = { id: revision.id, state: "error", message: limit.message };
      edit(null);
      pending.current = null;
      lock(false);
      repaint();
      return;
    }
    feedbackJob.current = { revision, owner: historyOwner };
    revision.recovery = undefined;
    const began = performance.now();
    const progress = (state: "loading" | "error", message: string) => {
      revision.progress = { id: revision.id, state, message };
      repaint();
    };
    flushSync(() => {
      revision.progress = { id: revision.id, state: "loading", message: "Kimi Code is designing your layout…" };
      lock(true);
      edit(null);
      explain("");
      notify("");
      repaint();
    });
    try {
      const result = await request(
        "/meli/scenes/" + saved.key + "/regenerate",
        "POST",
        {
          requestId: revision.requestId,
          ...(directory && { directory: { ...directory, group: historyOwner, id: revision.id.slice((historyOwner + "/layout-").length) } }),
          provider: "kimi-code",
          confirmed: true,
          scene: source,
          instruction: revision.note,
          context: generationContext(model, choices, capabilities),
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      const next = generatedScene(
        record(result) && result.scene,
        source,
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
      if (revision.conversation && record(result) && typeof result.reply === "string")
        revision.conversation.reply = result.reply.trim();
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
      history.complete(historyOwner, revision, next, owner.current === historyOwner ? currentSearchTurn.current : undefined);
      if (currentSignature.current === signature) show(saved.starred ?? saved.liked[0] ?? next);
      repaint();
    } catch (e) {
      if (!ctrl.signal.aborted) {
        if (directory && record(e) && e.status === 409) refreshHistory();
        const error = problem(e, "Meli couldn’t reach Kimi Code to generate this layout.");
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
    if (!spec || !saved || !ready || pending.current || history.discardReview(historyOwner)) return;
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
      observe(action);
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
    if (!command || command.id !== token.current) return;
    if (command.action === "regenerate") {
      token.current++;
      return draftLayout(noteText);
    }
    return vote(command.action, noteText);
  }
  const recovery = activeRevision?.progress?.state === "error" ? activeRevision.recovery : undefined;
  const duration = useRecoveryCountdown(recovery);
  const openingWait = useRecoveryCountdown(openRecovery);
  const recoveryActions: Action[] = [];
  function finishReview(decision: "keep" | "discard" | "save") {
    const current = draft.current;
    if (!review || !current || !sameChanges(review.changes, current) || activeHistory.current !== history ||
        owner.current !== historyOwner || currentSignature.current !== signature || !history.endDiscardReview(review, currentSearchTurn.current)) return;
    repaint();
    if (decision !== "keep") current.close(decision === "save");
  }
  if (review) {
    recoveryActions.push(
      {label: "Discard changes", invoke: () => finishReview("discard")},
      {label: "Keep editing", emphasis: "secondary", separatorBefore: false, invoke: () => finishReview("keep")},
      {label: "Save changes", emphasis: "primary", separatorBefore: true, invoke: () => finishReview("save")},
    );
  } else if (conversation?.conversation && !conversation.conversation.confirmed && !conversation.conversation.status) {
    if (conversation.conversation.eligible !== undefined) {
      recoveryActions.push({ label: "Cancel", disabled: !ready || busy, invoke: () => cancelProposal(conversation) });
    }
    if (conversation.conversation.eligible !== true) {
      if (!busy) recoveryActions.push({label: "Revise request", invoke: () => begin("regenerate", conversation.note)});
    } else recoveryActions.push({
      label: "Generate layout", emphasis: "primary", disabled: !ready || busy,
      invoke: () => generate(conversation),
    });
  } else if (recovery?.kind === "revise") {
    recoveryActions.push({ label: "Revise request", invoke: () => begin("regenerate") });
  } else if (activeRevision && recovery && recovery.kind !== "none") {
    recoveryActions.push({
      label: "Try again",
      detailLabel: duration,
      description: duration ? "Available in " + duration : undefined,
      disabled: !!duration || !ready || busy,
      invoke: () => void generate(activeRevision, true),
    });
  }
  const disabled =
    !enabled || !ready || !spec || busy || !!activeRevision?.progress || !!conversation || !!review;
  const actions: Action[] = (["like", "dislike", "regenerate"] as const).map(
    (action) => ({
      label: feedbackName[action] + " visual",
      glyph: action,
      disabled,
      ...(action === "regenerate"
        ? { description: "Generate a layout with Kimi Code on Fleet" }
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
    observe,
    requestDiscard: () => {
      if (!discardReview || !sameChanges(discardReview.changes, draft.current) ||
          activeHistory.current !== history || owner.current !== historyOwner || currentSignature.current !== signature ||
          !history.beginDiscardReview(historyOwner, discardReview.changes, currentSearchTurn.current)) return;
      edit(null);
      explain("");
      notify("");
      repaint();
    },
    ask: (text: string, fallback?: (words: string) => void) => {
      if (review && history.endDiscardReview(review, currentSearchTurn.current)) repaint();
      // Only a request to change this presentation belongs to the layout path.
      // Other work and directory commands keep their current routing.
      const pendingProposal = !!conversation?.conversation && !conversation.conversation.confirmed && !conversation.conversation.status;
      const generatedResult = !!activeRevision?.conversation?.confirmed && !activeRevision.progress;
      if (asksForLayout(text, choices) || ((pendingProposal || generatedResult) && followsLayout(text, pendingProposal))) {
        void draftLayout(text);
      } else if (fallback) {
        if (shapeKey && text.trim() && activeHistory.current === history && owner.current === historyOwner && currentSignature.current === signature)
          observeLayoutAsk(request, shapeKey, text, presentation);
        fallback(text);
      }
    },
    layoutVersions: !disabled && spec ? history.versions(historyOwner, saved?.versions, spec).map(({id, label, detail, selected}) => ({
      id, label, detail, selected,
      select: () => {
        if (activeHistory.current !== history || owner.current !== historyOwner || currentSignature.current !== signature ||
            pending.current || !ready || history.conversation(historyOwner) || history.discardReview(historyOwner)) return;
        history.remember(historyOwner, signature, spec, start ?? page);
        if (history.selectVersion(historyOwner, signature, id, saved?.versions)) {
          edit(null);
          explain("");
          repaint();
        }
      },
    })) : [],
    progress: review ? undefined : opening ?? activeRevision?.progress,
    conversation: !!conversation || !!review,
    hasRevisions: history.hasRevisions(historyOwner) || !!review,
    withHistory: (deck: ChoiceDeck): ChoiceDeck => opening && !review ? {
      ...deck, description: undefined, sections: undefined, choices: {layout: "stack", items: []}, progress: opening, start: 0,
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
          const state = history.conversation(historyOwner)?.conversation?.status;
          if (state === "reserved" || state === "unavailable") refreshHistory();
          repaint();
        },
        recoveryActions,
      ),
    groupId: review?.id ?? conversation?.conversation?.id ?? historyOwner,
    ready,
    page,
    setPage,
    actions,
    command: command
      ? {
          id: command.id,
          initialValue: command.initialValue,
          label: feedbackName[command.action],
          busy,
          placeholder:
            command.action === "regenerate"
              ? defaultLayoutRequest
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
