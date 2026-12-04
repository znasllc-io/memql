import { useReducer, useSyncExternalStore } from "react";

export type Appearance = "system" | "light" | "dark";
const storageKey = "contour.appearance";
const changed = "meli-appearance-change";
let transient: Appearance | undefined;

function snapshot(preview?: Appearance) {
  let stored: string | null | undefined = preview ?? transient;
  try {
    stored ??= localStorage.getItem(storageKey);
  } catch {}
  if (stored === "light" || stored === "dark") return stored;
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches
    ? "system-dark"
    : "system-light";
}

function subscribe(notify: () => void) {
  const media = window.matchMedia?.("(prefers-color-scheme: dark)");
  const sync = (event: StorageEvent) => {
    if (event.key === storageKey || event.key === null) {
      transient = undefined;
      notify();
    }
  };
  window.addEventListener("storage", sync);
  window.addEventListener(changed, notify);
  media?.addEventListener?.("change", notify);
  return () => {
    window.removeEventListener("storage", sync);
    window.removeEventListener(changed, notify);
    media?.removeEventListener?.("change", notify);
  };
}

export function setAppearance(value: Appearance) {
  try {
    if (value === "system") localStorage.removeItem(storageKey);
    else localStorage.setItem(storageKey, value);
    transient = undefined;
  } catch {
    transient = value;
  }
  window.dispatchEvent(new Event(changed));
}

export function useAppearance(preview?: Appearance): {
  preference: Appearance;
  night: boolean;
} {
  const value = useSyncExternalStore(subscribe, () => snapshot(preview));
  return {
    preference: value === "light" || value === "dark" ? value : "system",
    night: value === "dark" || value === "system-dark",
  };
}

// A Settings drill-in previews and updates the originating form's draft.
export function useInheritedAppearance(owner?: { appearanceDraft?: Appearance }) {
  const [, refresh] = useReducer((n: number) => n + 1, 0);
  const { night } = useAppearance(owner?.appearanceDraft);
  if (!owner) return undefined;
  return {
    night,
    toggle() {
      owner.appearanceDraft = night ? "light" : "dark";
      refresh();
    },
  };
}
