import {
  refusalSentence,
  renderMemQLValue,
  type Connection,
} from "@znasllc-io/memql-sdk-core/client";

export type AccountSwitchOutcome =
  | { ok: true; accountId: string }
  | { ok: false; refused: boolean; error: string };

export function accountSwitchRefused(error: unknown): boolean {
  return (error instanceof Error ? error.message : String(error)).includes("account_switch_refused");
}

/**
 * The one account-switch call. renderMemQLValue is the quoting boundary: an id
 * is data, never a fragment of executable MemQL interpolated by hand.
 */
export async function switchAccount(
  connection: Connection | null,
  accountId: string,
  options: { signal?: AbortSignal; onRefused?: () => Promise<void> } = {},
): Promise<AccountSwitchOutcome> {
  const requested = accountId.trim();
  if (connection === null) return { ok: false, refused: false, error: "Not connected to the cluster." };
  if (requested === "") return { ok: false, refused: false, error: "Choose an account first." };
  try {
    const result = await connection.query.executeNamed(
      "accountSwitch",
      `builtin accountSwitch(accountId: ${renderMemQLValue(requested)})`,
      { signal: options.signal },
    );
    const answered = result.single()?.["accountId"];
    if (typeof answered !== "string" || answered.trim() === "") {
      return { ok: false, refused: false, error: "The switch was not confirmed." };
    }
    return { ok: true, accountId: answered.trim() };
  } catch (error) {
    const refused = accountSwitchRefused(error);
    if (refused) await options.onRefused?.();
    return { ok: false, refused, error: refusalSentence(error, "accountSwitch") };
  }
}

export interface AccountSessionPorts {
  reload: () => void;
  openChannel: (name: string) => Pick<BroadcastChannel, "postMessage" | "close" | "addEventListener" | "removeEventListener"> | null;
}

/** Replaceable at the browser boundary, including by the UI tests and QA scene. */
export const accountSessionPorts: AccountSessionPorts = {
  reload: () => window.location.reload(),
  openChannel: (name) => typeof BroadcastChannel === "undefined" ? null : new BroadcastChannel(name),
};

export function accountSessionChannel(sessionId: string): string {
  return `memql-os-account-session:${sessionId.trim()}`;
}

/** Tell the other tabs of THIS sign-in session, then rebuild this tab too. */
export function completeAccountSwitch(sessionId: string, ports: AccountSessionPorts = accountSessionPorts): void {
  const id = sessionId.trim();
  if (id !== "") {
    const channel = ports.openChannel(accountSessionChannel(id));
    channel?.postMessage({ type: "account_switched", sessionId: id });
    channel?.close();
  }
  ports.reload();
}

export function accountStreamEnded(reason: string | undefined): boolean {
  return reason === "account_switched" || reason === "account_left";
}

type AccountReloadConnection = Pick<Connection, "onStatusChange">;

/**
 * Other tabs normally hear the BroadcastChannel; the stream close is the
 * fallback, and also covers an account place lost without a local broadcast.
 * The once guard makes a close and a broadcast in the same tick one reload.
 */
export function watchAccountSession(
  connection: AccountReloadConnection | null,
  sessionId: string,
  ports: AccountSessionPorts = accountSessionPorts,
): () => void {
  let reloaded = false;
  const reload = () => {
    if (reloaded) return;
    reloaded = true;
    ports.reload();
  };
  const id = sessionId.trim();
  const channel = id === "" ? null : ports.openChannel(accountSessionChannel(id));
  const onMessage = (event: Event) => {
    const data = (event as MessageEvent).data as { type?: unknown; sessionId?: unknown } | null;
    if (data?.type === "account_switched" && data.sessionId === id) reload();
  };
  channel?.addEventListener("message", onMessage);
  const unsubscribe = connection?.onStatusChange?.((event) => {
    if (accountStreamEnded(event.closeReason)) reload();
  });
  return () => {
    channel?.removeEventListener("message", onMessage);
    channel?.close();
    unsubscribe?.();
  };
}
