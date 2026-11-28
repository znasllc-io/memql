// Park a Callkey approval only in the OS tab that received it. The request is
// removed before sign-in or window-state persistence. The exchange verifier
// stays in the initiating Callkey tab.
let settings = false;
let requestID = "";

export function captureCalendarOpen(win: Window) {
  const url = new URL(win.location.href);
  if (url.pathname !== "/" || url.searchParams.get("calendar") !== "settings") return;
  settings = true;
  url.searchParams.delete("calendar");
  const fragment = new URLSearchParams(url.hash.slice(1));
  if (fragment.has("callkeyRequest")) {
    const request = fragment.get("callkeyRequest") || "";
    requestID = /^[A-Za-z0-9_-]{43}$/.test(request) ? request : "";
    fragment.delete("callkeyRequest");
    url.hash = fragment.toString();
  }
  win.history.replaceState({}, "", url.pathname + url.search + url.hash);
}

export function takeCalendarSettings() {
  const pending = settings;
  settings = false;
  return pending;
}

export function takeCallkeyRequest() {
  const request = requestID;
  requestID = "";
  return request;
}
