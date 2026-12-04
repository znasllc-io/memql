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
      throw new InputHint("Your session has changed. Reconnect to continue.");
    const request = () =>
      fetch(path, {
        method,
        signal,
        credentials: "same-origin",
        redirect: "error",
        headers: {
          Accept: "application/json",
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
): Promise<{ key: string; spec: Scene | null; rejected: Scene[] }> {
  async function read(sceneScope: string) {
    const key = await shapeHash(sceneScope, schema, content);
    signal.throwIfAborted();
    const data = await request("/meli/scenes/" + key, "GET", undefined, signal);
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
  const rejected = Array.isArray(data.rejected)
    ? data.rejected.flatMap((s) => checkedScene(s, content.fields) ?? [])
    : [];
  const cached = checkedScene(data.scene, content.fields);
  let proposal = content.proposed;
  if (legacy) {
    // Old receipts automatically saved 4 for long rows or 6 for short cards.
    // Only that historical default is ambiguous; keep custom counts.
    const initial = checkedScene(content.proposed, content.fields);
    const first = initial?.parts?.find(
      (part) => part.type === "records" || part.type === "summary",
    );
    const automatic = first?.type === "records" ? 4 : 6;
    const migrate = (raw: unknown) => {
      const scene = checkedScene(raw, content.fields);
      if (!scene?.layout || scene.layout.pageSize !== automatic) return scene;
      const layout = { ...scene.layout };
      delete layout.pageSize;
      return { ...scene, layout };
    };
    if (!cached && !rejected.length)
      proposal = migrate(legacy.data.scene) ?? proposal;
    const seen = new Set(rejected.map(sceneKey));
    // Respect a newer current preference even if the corresponding legacy
    // visual appears in the old rejection list.
    if (cached) seen.add(sceneKey(cached));
    if (Array.isArray(legacy.data.rejected))
      for (const raw of legacy.data.rejected) {
        const prior = migrate(raw);
        if (!prior) continue;
        const id = sceneKey(prior);
        if (!seen.has(id)) {
          seen.add(id);
          rejected.push(prior);
        }
      }
  }
  if (cached) return { key, spec: cached, rejected };
  const spec = compose(content, rejected, proposal);
  if (!spec) return { key, spec: null, rejected };
  const saved = await request(path, "PUT", { scene: spec }, signal);
  return {
    key,
    spec: (record(saved) && checkedScene(saved.scene, content.fields)) || spec,
    rejected,
  };
}
