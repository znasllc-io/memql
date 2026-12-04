import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { CanvasPosition } from "./navigation";
import { flushSync } from "react-dom";
import { fetchScene, type Request } from "./data";
import { problem, temporaryFailure, type MeliMessage } from "./problems";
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
  }: {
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
  const [spec, show] = useState(initial),
    [saved, save] = useState<{ key: string; rejected: Scene[] } | null>(null);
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
            save(result);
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
  async function submit(noteText: string) {
    if (!command || !spec || !saved || pending.current) return;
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
    if (action === "regenerate" && !revision.replacement) {
      explain(
        "Every available layout has been tried. Add a grouping or spacing instruction to choose a different layout.",
      );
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
      show(revision.replacement ?? (action === "dislike" ? null : spec));
      if (action !== "like") setPage(0);
      closeCommand();
      notify(
        action === "like"
          ? "Like saved."
          : action === "dislike"
            ? "Dislike saved."
            : "New layout saved.",
      );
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
      disabled: !enabled || !saved || !spec || busy,
      invoke: () => begin(action),
    }),
  );
  return {
    spec,
    ready: !!saved,
    page,
    setPage,
    actions,
    command: command
      ? {
          id: command.id,
          label: feedbackName[command.action],
          busy,
          submit: (text: string) => void submit(text),
          cancel: closeCommand,
        }
      : undefined,
    message: failure || note,
    guidance: typeof failure === "string" ? failure : "",
  };
}
