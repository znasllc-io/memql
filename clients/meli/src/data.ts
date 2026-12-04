import { MeliFailure, InputHint, supportId } from "./problems";
import type { CredentialSource } from "./runtime/identity";
import {
  checkedScene,
  compose,
  shapeHash,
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
        throw Object.assign(new MeliFailure("Sign in again to continue.", data), { status: response.status });
      if (response.status === 403)
        throw Object.assign(new MeliFailure("You don’t have access to this action.", data), { status: response.status });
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
): Promise<{ key: string; spec: Scene | null; rejected: Scene[] }> {
  const key = await shapeHash(scope, schema, content),
    path = "/meli/scenes/" + key;
  const data = await request(path, "GET", undefined, signal);
  signal.throwIfAborted();
  const rejected =
    record(data) && Array.isArray(data.rejected)
      ? data.rejected.flatMap((s) => checkedScene(s, content.fields) ?? [])
      : [];
  const cached = record(data) ? checkedScene(data.scene, content.fields) : null;
  if (cached) return { key, spec: cached, rejected };
  const spec = compose(content, rejected, content.proposed);
  if (!spec) return { key, spec: null, rejected };
  const saved = await request(path, "PUT", { scene: spec }, signal);
  return {
    key,
    spec: (record(saved) && checkedScene(saved.scene, content.fields)) || spec,
    rejected,
  };
}
