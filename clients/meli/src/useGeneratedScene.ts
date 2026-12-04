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
import type { ChoiceDeck } from "./choiceDeck";
import { VisualHistory, type VisualRevision } from "./visualHistory";
import {
  messageText,
  problem,
  temporaryFailure,
  type MeliFailure,
  type MeliMessage,
} from "./problems";
import {
  compose,
  sceneSignature,
  type Content,
  type Data,
  type Scene,
} from "./scene";
import {
  feedbackName,
  revise,
  sceneEquals,
  type FeedbackAction,
  type UtilityCapabilities,
} from "./visualFeedback";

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
    historyOwner = "original",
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
    authorityKey?: string;
    start?: number;
    choices?: boolean;
    enabled?: boolean;
    resetOn?: object;
    capabilities?: UtilityCapabilities;
    previousDeckScope?: string;
    position?: Pick<CanvasPosition, "resultOffset">;
  } = {},
) {
  const signature = sceneSignature(scope, schema, model);
  const initial = useMemo(() => compose(model, [], model.proposed), [model]);
  const history = useMemo(
    () => new VisualHistory(),
    [request, scope, resetOn, position, authorityKey],
  );
  const [, repaint] = useReducer((n: number) => n + 1, 0);
  const [cached, show] = useState(initial),
    [saved, save] = useState<{
      key: string;
      signature: string;
      rejected: Scene[];
    } | null>(null);
  useLayoutEffect(() => {
    if (history.checkShape(historyOwner, signature)) repaint();
  }, [history, historyOwner, signature]);
  useLayoutEffect(() => {
    if (rememberSearch && saved?.signature === signature && cached)
      history.remember(historyOwner, signature, cached, start ?? 0);
  }, [history, historyOwner, rememberSearch, signature, saved, cached, start]);
  const spec = history.scene(historyOwner, cached);
  const activeRevision = history.selected(historyOwner);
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
  useEffect(() => {
    const ctrl = new AbortController();
    show(initial);
    save(null);
    setPage(position?.resultOffset ?? 0);
    notify("");
    explain("");
    edit(null);
    lock(false);
    let retryable = false;
    function load() {
      retryable = false;
      fetchScene(request, scope, schema, model, ctrl.signal, previousDeckScope)
        .then((result) => {
          if (!ctrl.signal.aborted) {
            show(result.spec);
            save({ ...result, signature });
            notify("");
          }
        })
        .catch((e) => {
          if (!ctrl.signal.aborted) {
            retryable = temporaryFailure(e);
            notify(problem(e, "Meli couldn’t load your visual preferences."));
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
          job.revision.retryable = true;
        }
      }
      feedbackJob.current = null;
      pending.current = null;
    };
    // Only the authorized request and the data-free shape identify a preference.
    // Changing the selected option, its current value or page must keep an open command.
  }, [
    request,
    signature,
    enabled,
    resetOn,
    previousDeckScope,
    position,
    setPage,
    history,
  ]);
  function begin(action: FeedbackAction) {
    if (!spec || !saved || pending.current) return;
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
      document
        .querySelector<HTMLButtonElement>('button[aria-label="' + label + '"]')
        ?.focus({ preventScroll: true });
    });
  }
  async function regenerate(noteText: string, retry?: VisualRevision) {
    if (!spec || !saved || pending.current) return;
    const ctrl = new AbortController();
    pending.current = ctrl;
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
    feedbackJob.current = { revision };
    revision.retryable = false;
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
      const next = revise(
        "regenerate",
        noteText,
        spec,
        model,
        saved.rejected,
        choices,
        capabilities,
      );
      if (next.problem || !next.replacement) {
        progress(
          "error",
          next.problem ??
            "Every available layout has been tried. Try a different spacing or grouping.",
        );
        return;
      }
      progress("loading", "Saving your layout…");
      await request(
        "/meli/scenes/" + saved.key + "/feedback",
        "POST",
        {
          scene: spec,
          action: "regenerate",
          replacement: next.replacement,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      feedbackJob.current!.stored = next.replacement;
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
      revision.scene = next.replacement;
      revision.progress = undefined;
      show(next.replacement);
      repaint();
    } catch (e) {
      if (!ctrl.signal.aborted) {
        const error = problem(e, "Meli couldn’t save this layout.");
        revision.retryable = true;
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

  async function submit(noteText: string) {
    if (!command || !spec || !saved || pending.current) return;
    if (command.action === "regenerate") return regenerate(noteText);
    const { action } = command,
      revision = revise(
        action,
        noteText,
        spec,
        model,
        saved.rejected,
        choices,
        capabilities,
      );
    if (revision.problem) {
      explain(revision.problem);
      return;
    }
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
          ...(revision.replacement
            ? { replacement: revision.replacement }
            : {}),
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) return;
      const rejected =
        action === "dislike"
          ? [...saved.rejected, spec]
          : action === "like"
            ? saved.rejected.filter((s) => !sceneEquals(s, spec))
            : saved.rejected;
      save({ ...saved, rejected });
      const next = revision.replacement ?? (action === "dislike" ? null : spec);
      if (next) history.replace(historyOwner, next);
      else history.clear(historyOwner);
      show(next);
      if (action !== "like") setPage(0);
      closeCommand();
      notify(action === "like" ? "Like saved." : "Dislike saved.");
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
  const actions = (["like", "dislike", "regenerate"] as const).map(
    (action) => ({
      label: feedbackName[action] + " visual",
      glyph: action,
      disabled:
        !enabled || !saved || !spec || busy || !!activeRevision?.progress,
      invoke: () => begin(action),
    }),
  );
  return {
    spec,
    cached,
    progress: activeRevision?.progress,
    hasRevisions: history.hasRevisions(historyOwner),
    withHistory: (deck: ChoiceDeck) =>
      history.deck(
        deck,
        historyOwner,
        authorityKey ?? signature,
        () => {
          edit(null);
          explain("");
          repaint();
        },
        activeRevision?.progress?.state === "error"
          ? [
              ...(activeRevision.retryable
                ? [
                    {
                      label: "Try again",
                      invoke: () =>
                        void regenerate(activeRevision.note, activeRevision),
                    },
                  ]
                : []),
              { label: "Revise request", invoke: () => begin("regenerate") },
            ]
          : [],
      ),
    ready: !!saved,
    page,
    setPage,
    actions,
    command: command
      ? {
          id: command.id,
          label: feedbackName[command.action],
          busy,
          submit,
          cancel: closeCommand,
        }
      : undefined,
    message: failure || note,
    guidance: typeof failure === "string" ? failure : "",
  };
}
