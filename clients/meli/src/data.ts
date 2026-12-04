import type { generationContext } from "./visualFeedback";
import { LayoutRequestHint, readLayoutRecovery, remainingWait } from "./generationRecovery";
import { MeliFailure, InputHint, supportId } from "./problems";
import type { CredentialSource } from "./runtime/identity";
import {
  checkedScene,
  compose,
  shapeHash,
  sceneKey,
  type Scene,
  type Content,
  type Data,
  record,
} from "./scene";
export function api(source: CredentialSource) {
  return async (
    path: string,
    method = "GET",
    body?: unknown,
    signal?: AbortSignal,
  ): Promise<unknown> => {
    let bearer = await source.bearer();
    if (!bearer)
      throw Object.assign(new InputHint("Your session has changed. Reconnect to continue."), { status: 401 });
    const request = () =>
      fetch(path, {
        method,
        signal,
        credentials: "same-origin",
        redirect: "error",
        headers: {
          Accept: "application/json",
          ...(/^\/meli\/scenes\/[a-f0-9]{64}\/(?:preview|session-layouts)(?:\?|$)/.test(path)
            ? { "Meli-Layout-Reply": "generated" } : {}),
          ...(bearer ? { Authorization: "Bearer " + bearer } : {}),
          ...(body === undefined ? {} : { "Content-Type": "application/json" }),
        },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
    let response = await request();
    if (response.status === 401) {
      bearer = await source.refresh();
      if (bearer) response = await request();
    }
    if (!response.ok) {
      const data = await response.json().catch(() => null);
      if (response.status === 401)
        throw Object.assign(
          new MeliFailure("Sign in again to continue.", data),
          { status: response.status },
        );
      if (response.status === 403)
        throw Object.assign(
          new MeliFailure("You don’t have access to this action.", data),
          { status: response.status },
        );
      // This route returns a short explanation for a model refusal, quota, or
      // Fleet availability. Keep it in the pending revision on the canvas.
      if (/^\/meli\/scenes\/[a-f0-9]{64}\/(?:regenerate|initialize)$/.test(path)) {
        const text =
          record(data) && typeof data.message === "string"
            ? data.message.slice(0, 360)
            : "";
        const hints: Record<number, string> = {
          409: "This layout request is already running.",
          410: "The previous layout attempt did not finish.",
          422: "This layout request could not be applied to the view.",
          429: "You’ve reached your daily layout generation limit. Your saved layouts are available.",
        };
        const hint = hints[response.status];
        const failure = hint
          ? new LayoutRequestHint(text || hint, response.status, readLayoutRecovery(response, data),
              response.status === 429 && record(data) && data.code === "daily_layout_limit")
          : new MeliFailure(
              text || "Kimi Code could not finish this layout request.",
              data,
            );
        throw Object.assign(failure, { status: response.status });
      }
      throw Object.assign(new Error("The request failed."), {
        errorId: supportId(data),
        status: response.status,
      });
    }
    if (response.status === 204) return null;
    return response.json();
  };
}
export type Request = ReturnType<typeof api>;
export async function fetchScene(
  request: Request,
  scope: string,
  schema: Data,
  content: Content,
  signal: AbortSignal,
  previousDeckScope?: string,
  firstOpen?: {
    workGoalId: string;
    context: ReturnType<typeof generationContext>;
    generating: () => void;
  },
): Promise<{
  key: string;
  spec: Scene | null;
  rejected: Scene[];
  liked: Scene[];
  starred: Scene | null;
  versions: Scene[];
}> {
  const workQuery = firstOpen ? "?" + new URLSearchParams({ workGoalId: firstOpen.workGoalId,
    workSurface: firstOpen.context.view === "Settings" ? "settings" : "apps" }) : "";
  async function read(sceneScope: string) {
    const key = await shapeHash(sceneScope, schema, content);
    signal.throwIfAborted();
    const data = await request("/meli/scenes/" + key + (sceneScope === scope ? workQuery : ""), "GET", undefined, signal);
    signal.throwIfAborted();
    return { key, data: record(data) ? data : {} };
  }
  // Both scopes belong to the current verified request. A layout may have a
  // newer selection and older exclusions; read both without replaying votes.
  const [current, legacy] = await Promise.all([
    read(scope),
    previousDeckScope ? read(previousDeckScope) : undefined,
  ]);
  const { key, data } = current;
  const path = "/meli/scenes/" + key;
  const checked = (raw: unknown) =>
    checkedScene(raw, content.fields, content.segmented);
  // Old receipts automatically saved 4 for long rows or 6 for short cards.
  // Only that historical default is ambiguous; keep custom counts.
  const first = checked(content.proposed)?.parts?.find(
    (part) => part.type === "records" || part.type === "summary",
  );
  const automatic = first?.type === "records" ? 4 : 6;
  function migrate(raw: unknown) {
    const scene = checked(raw);
    if (!scene?.layout || scene.layout.pageSize !== automatic) return scene;
    const layout = { ...scene.layout };
    delete layout.pageSize;
    return { ...scene, layout };
  }
  function snapshot(data: Data) {
    const rejected = Array.isArray(data.rejected)
      ? data.rejected.flatMap((s) => checked(s) ?? [])
      : [];
    const starred = checked(data.default ?? data.starred);
    const liked = Array.isArray(data.liked)
      ? data.liked.flatMap((s) => checked(s) ?? [])
      : [];
    const spec = starred ?? checked(data.scene) ?? liked[0] ?? null;
    // Respect a newer selection in the deck even if it was excluded in the
    // previous scope. Carry all other legacy exclusions over without voting.
    if (Array.isArray(legacy?.data.rejected)) {
      const seen = new Set(rejected.map(sceneKey));
      if (spec) seen.add(sceneKey(spec));
      for (const raw of legacy.data.rejected) {
        const prior = migrate(raw);
        if (prior && !seen.has(sceneKey(prior))) {
          seen.add(sceneKey(prior));
          rejected.push(prior);
        }
      }
    }
    const versions = Array.isArray(data.versions) ? data.versions.flatMap(raw => checked(raw) ?? []) : [];
    return { key, spec, rejected, liked, starred, versions };
  }
  const state = snapshot(data);
  if (state.spec) return state;
  const prior = legacy && !(Array.isArray(data.rejected) && data.rejected.some(checked))
    ? migrate(legacy.data.scene)
    : null;
  const spec = compose(content, state.rejected, prior ?? content.proposed);
  if (!spec) return state;
  let saved: unknown;
  if (firstOpen && !prior) {
    firstOpen.generating();
    const body = { requestId: crypto.randomUUID(), provider: "kimi-code", scene: spec, instruction: "",
      workGoalId: firstOpen.workGoalId, context: firstOpen.context };
    for (;;) {
      try {
        saved = await request(path + "/initialize", "POST", body, signal);
        break;
      } catch (e) {
        if (!(e instanceof LayoutRequestHint && e.status === 409 && e.recovery.kind === "retryAfter")) throw e;
        // A different tab or device is already generating this view. Await its
        // committed default instead of launching a second inference.
        await new Promise<void>((resolve, reject) => {
          signal.throwIfAborted();
          const abort = () => { clearTimeout(timer); reject(signal.reason); };
          const timer = setTimeout(() => { signal.removeEventListener("abort", abort); resolve(); },
            Math.max(150, Math.min(5000, remainingWait(e.recovery))));
          signal.addEventListener("abort", abort, { once:true });
        });
      }
    }
    if (!record(saved) || !snapshot(saved).spec)
      throw new MeliFailure("Meli couldn’t open the generated layout.");
  } else {
    saved = await request(path + workQuery, "PUT", {
      scene: spec,
      ...(legacy ? { previousShape: legacy.key } : {}),
    }, signal);
  }
  signal.throwIfAborted();
  if (!record(saved)) return { ...state, spec };
  // Use the committed winner if another client registered a layout or changed
  // its default or vote while the initial read was in flight.
  const registered = snapshot(saved);
  registered.spec ??= compose(content, registered.rejected, spec);
  return registered;
}
