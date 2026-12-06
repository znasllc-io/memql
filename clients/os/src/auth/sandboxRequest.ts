/** The challenge identifies the initiating browser. Its secret stays at the sandbox. */
export interface SandboxRequest {
  siteId: string;
  hostname: string;
  challenge: string;
}
const key = "memql-sandbox-signin";
const lifetime = 10 * 60_000;

function valid(request: SandboxRequest): boolean {
  return (
    /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(request.siteId) &&
    request.hostname.length <= 253 &&
    /^[a-z0-9-]+(?:\.[a-z0-9-]+)+$/.test(request.hostname) &&
    /^[a-f0-9]{64}$/.test(request.challenge)
  );
}

export function readSandboxRequest(win: Window): SandboxRequest | null {
  const url = new URL(win.location.href);
  if (url.searchParams.has("sandboxSite")) {
    const request = {
      siteId: url.searchParams.get("sandboxSite") ?? "",
      hostname: url.searchParams.get("sandboxHost") ?? "",
      challenge: url.searchParams.get("sandboxChallenge") ?? "",
    };
    for (const name of ["sandboxSite", "sandboxHost", "sandboxChallenge"])
      url.searchParams.delete(name);
    win.history.replaceState({}, "", url.pathname + url.search + url.hash);
    if (!valid(request)) return null;
    const record = JSON.stringify({ request, time: Date.now() });
    try {
      win.sessionStorage.setItem(key, record);
      win.localStorage.setItem(key, record);
    } catch {
      /* The current navigation can still finish. */
    }
    return request;
  }
  try {
    // Magic links can return in a new tab. Only an identity callback may
    // recover that cross-tab intent. An ordinary OS visit opens the desktop.
    const callback =
      url.pathname === "/auth/callback" || url.pathname === "/auth/complete";
    const raw =
      win.sessionStorage.getItem(key) ||
      (callback && win.localStorage.getItem(key));
    if (raw) {
      const { request, time } = JSON.parse(raw);
      if (
        Number.isFinite(time) &&
        time <= Date.now() &&
        Date.now() - time < lifetime &&
        valid(request)
      )
        return request;
    }
  } catch {
    /* Storage can be unavailable or from an older release. */
  }
  return null;
}

export function finishSandboxRequest(win: Window, request: SandboxRequest) {
  for (const name of ["localStorage", "sessionStorage"] as const) {
    try {
      const storage = win[name];
      const saved = JSON.parse(storage.getItem(key) ?? "null");
      if (saved?.request?.challenge === request.challenge)
        storage.removeItem(key);
    } catch {
      /* No stored request. */
    }
  }
}

export function sandboxReturnUrl(request: SandboxRequest, value: unknown) {
  if (typeof value !== "string") throw Error("Invalid sandbox response");
  const url = new URL(value);
  if (
    url.origin !== "https://" + request.hostname ||
    url.username ||
    url.password ||
    url.hash ||
    [...url.searchParams].length !== 1 ||
    url.pathname !== "/_memql/preview" ||
    !/^mql_prv_[A-Za-z0-9_-]{43}$/.test(url.searchParams.get("grant") ?? "")
  )
    throw Error("Invalid sandbox response");
  return url.href;
}
