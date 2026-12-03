import { InputHint, MeliFailure } from "../problems";
import { record } from "../scene";
export interface CredentialSource {
  bearer(): Promise<string | null>;
  refresh(): Promise<string | null>;
}
export interface Settings {
  identityUrl: string;
  wsUrl: string;
}
export async function settings(): Promise<Settings> {
  const res = await fetch("/runtime-config.json", {
    cache: "no-store",
    redirect: "error",
  });
  if (!res.ok)
    throw Object.assign(Error("The cluster has not published Meli’s identity settings."), { status: res.status });
  const raw: unknown = await res.json();
  if (
    !record(raw) ||
    raw.oauthClientId !== "memql-meli" ||
    typeof raw.identityUrl !== "string" ||
    !raw.identityUrl
  )
    throw Error("Meli’s identity client is unavailable.");
  const identity = new URL(raw.identityUrl);
  if (identity.protocol !== "https:" || identity.username || identity.password)
    throw Error("The cluster identity origin is invalid.");
  const ws = new URL(
    typeof raw.wsUrl === "string" ? raw.wsUrl : "/memql/ws",
    location.origin,
  );
  if (
    ws.host !== location.host ||
    !["/memql/ws", "/_memql/ws"].includes(ws.pathname) ||
    ws.search ||
    ws.hash ||
    ws.username ||
    ws.password
  )
    throw Error("Meli’s cluster endpoint is invalid.");
  return { identityUrl: identity.origin, wsUrl: ws.pathname };
}
const key = "meli.oauth.pending";
export const sessionChangeKey = "meli.session.changed";
const ttl = 15 * 60 * 1000;
function validAt(at: unknown) {
  return (
    typeof at === "number" &&
    Number.isFinite(at) &&
    at <= Date.now() &&
    Date.now() - at <= ttl
  );
}
function expirePending() {
  for (const item of Object.keys(localStorage)) {
    if (!item.startsWith(key + ".")) continue;
    try {
      const data = JSON.parse(localStorage.getItem(item) ?? "null");
      if (record(data) && validAt(data.at)) continue;
    } catch {}
    localStorage.removeItem(item);
  }
}
function sessionChanged() {
  localStorage.setItem(sessionChangeKey, crypto.randomUUID());
}

const base64url = (bytes: Uint8Array) =>
  btoa(String.fromCharCode(...bytes))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
export async function authorize(s: Settings) {
  const verifier = base64url(crypto.getRandomValues(new Uint8Array(48))),
    state = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const challenge = base64url(
    new Uint8Array(
      await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)),
    ),
  );
  expirePending();
  localStorage.setItem(
    key + "." + state,
    JSON.stringify({ verifier, state, at: Date.now() }),
  );
  const url = new URL("/authorize", s.identityUrl);
  url.search = new URLSearchParams({
    response_type: "code",
    client_id: "memql-meli",
    redirect_uri: location.origin + "/auth/callback",
    state,
    code_challenge: challenge,
    code_challenge_method: "S256",
  }).toString();
  location.assign(url);
}
export class Identity implements CredentialSource {
  private token = "";
  private until = 0;
  private flight: Promise<string | null> | undefined;
  async complete() {
    if (location.pathname !== "/auth/callback") return;

    const query = new URLSearchParams(location.search),
      code = query.get("code"),
      state = query.get("state") ?? "";
    const recordKey = key + "." + state;
    const saved: unknown = /^[A-Za-z0-9_-]{43}$/.test(state)
      ? await navigator.locks.request(recordKey, () => {
          const raw = localStorage.getItem(recordKey);
          localStorage.removeItem(recordKey);
          return raw ? JSON.parse(raw) : null;
        })
      : null;
    history.replaceState(null, "", "/");
    if (
      !code ||
      !record(saved) ||
      typeof saved.verifier !== "string" ||
      typeof saved.state !== "string" ||
      saved.state !== query.get("state") ||
      !validAt(saved.at)
    )
      throw new InputHint("The sign-in request expired. Start sign-in again.");
    const response = await fetch("/oauth/token", {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        grant_type: "authorization_code",
        client_id: "memql-meli",
        redirect_uri: location.origin + "/auth/callback",
        code,
        code_verifier: saved.verifier,
      }),
    });
    if (!response.ok)
      throw Error("The cluster could not confirm this sign-in.");
    sessionChanged();
  }
  bearer = async () =>
    this.token && Date.now() < this.until ? this.token : this.refresh();
  refresh = () =>
    (this.flight ??= (async () => {
      const request = async () => {
        const r = await fetch("/auth/refresh", {
          method: "POST",
          credentials: "same-origin",
          cache: "no-store",
          redirect: "error",
          headers: { "Content-Type": "application/json" },
          body: "{}",
          signal: AbortSignal.timeout(15000),
        });
        if (r.status === 401 || r.status === 403) {
          this.token = "";
          this.until = 0;
          return null;
        }
        if (!r.ok) {
          const payload = await r.json().catch(() => null);
          // The refresh service logs the reference in this exact diagnostic.
          // Its legacy JSON envelope also contains a separately generated ID.
          const id = record(payload) && payload.error === "internal_error" &&
            typeof payload.message === "string" &&
            /^refresh failed; reference (ERR-[a-f0-9]{6})$/.exec(payload.message)?.[1];
          throw Object.assign(new MeliFailure("Cluster identity is temporarily unavailable.", id ? { errorId: id } : undefined), { status: r.status });
        }
        const v: unknown = await r.json();
        if (
          !record(v) ||
          typeof v.access_token !== "string" ||
          !v.access_token ||
          typeof v.expires_in !== "number" ||
          !Number.isFinite(v.expires_in) ||
          v.expires_in <= 0
        )
          throw Error("The identity service returned no valid session.");
        this.token = v.access_token;
        this.until =
          Date.now() +
          v.expires_in * 1000 -
          Math.min(v.expires_in * 250, 30000);
        return this.token;
      };
      if (!navigator.locks)
        throw Error("This browser cannot coordinate secure session refresh.");
      return navigator.locks.request(
        "memql:identity:refresh",
        { mode: "exclusive", signal: AbortSignal.timeout(18000) },
        request,
      );
    })().finally(() => {
      this.flight = undefined;
    }));
  async logout() {
    const token = await this.bearer();
    const res = await fetch("/auth/logout", {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
      headers: {
        "Content-Type": "application/json",
        ...(token ? { Authorization: "Bearer " + token } : {}),
      },
      body: "{}",
    });
    if (!res.ok && res.status !== 401)
      throw Error("The cluster could not sign out this session.");
    this.token = "";
    this.until = 0;
    sessionChanged();
    location.replace("/");
  }
}
