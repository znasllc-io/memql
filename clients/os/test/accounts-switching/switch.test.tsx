import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => h.connection }));

import { AccountsPanel } from "../../src/chrome/accounts/AccountsPanel";
import {
  accountSessionChannel,
  accountSessionPorts,
  watchAccountSession,
  type AccountSessionPorts,
} from "../../src/chrome/accounts/switchAccount";
import { SessionProvider, type SessionFacts } from "../../src/chrome/access";
import { useOs } from "../../src/chrome/state";
import { UNKNOWN_RUNTIME_CONFIG } from "../../src/cluster/config";
import { rowsResult } from "../cluster/harness";
import { withOs } from "../setup/harness";
import { CONFIRM_SETTLE_MS } from "../../src/kit/pressHold";

const ACCOUNTS = [
  { accountId: "self", name: "Primary", primary: true, role: "owner" },
  { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
];

function OpenFiles() {
  const { actions } = useOs();
  return <button onClick={() => actions.openApp("files", "browse")}>open files</button>;
}

function mount(executeNamed = vi.fn(async () => rowsResult([{ accountId: "acme", setBy: "chosen" }]))) {
  h.connection = { query: { executeNamed } };
  const reloadAccounts = vi.fn(async () => {});
  const facts: SessionFacts = {
    access: {
      userId: "u-1", primaryEmail: "ada@example.test", role: "owner", roleName: "Owner", rank: 400,
      sessionId: "session-1", sessionAccountId: "self", sessionAccountSetBy: "chosen",
    },
    config: UNKNOWN_RUNTIME_CONFIG,
    accounts: {
      status: "ready",
      value: { accounts: ACCOUNTS, sessionAccountId: "self", sessionAccountSetBy: "chosen" },
      error: "", reload: reloadAccounts,
    },
  };
  render(<SessionProvider value={facts}>{withOs(<><OpenFiles /><AccountsPanel /></>, "owner")}</SessionProvider>);
  return { executeNamed, reloadAccounts };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  h.connection = null;
});

describe("switching from the shared account panel", () => {
  it("switches at once with no other window, broadcasts, and reloads", async () => {
    const reload = vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    const postMessage = vi.fn();
    const close = vi.fn();
    vi.spyOn(accountSessionPorts, "openChannel").mockReturnValue({ postMessage, close, addEventListener: vi.fn(), removeEventListener: vi.fn() } as never);
    const { executeNamed, reloadAccounts } = mount();
    fireEvent.click(screen.getByText("Acme"));
    await waitFor(() => expect(reload).toHaveBeenCalledOnce());
    expect(executeNamed).toHaveBeenCalledWith("accountSwitch", 'builtin accountSwitch(accountId: "acme")', { signal: undefined });
    expect(reloadAccounts).not.toHaveBeenCalled();
    expect(postMessage).toHaveBeenCalledWith({ type: "account_switched", sessionId: "session-1" });
    expect(close).toHaveBeenCalledOnce();
  });

  it("asks in place only when another app's window is open", async () => {
    vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    const { executeNamed } = mount();
    fireEvent.click(screen.getByRole("button", { name: "open files" }));
    fireEvent.click(screen.getByText("Acme"));
    expect(screen.getByText("Switch to Acme? Your open windows close.")).toBeTruthy();
    expect(executeNamed).not.toHaveBeenCalled();
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, CONFIRM_SETTLE_MS + 10)); });
    fireEvent.click(screen.getByRole("button", { name: "Switch" }));
    await waitFor(() => expect(executeNamed).toHaveBeenCalledOnce());
  });

  it("reads again after a refused switch and asks the person to review it", async () => {
    const reload = vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    const executeNamed = vi.fn(async () => { throw new Error("account_switch_refused: no longer active"); });
    const { reloadAccounts } = mount(executeNamed);
    fireEvent.click(screen.getByText("Acme"));
    expect(await screen.findByText("That account is no longer available. Review the list and try again.")).toBeTruthy();
    expect(reloadAccounts).toHaveBeenCalledOnce();
    expect(reload).not.toHaveBeenCalled();
  });
});

describe("the other-tab and stream-close reloads", () => {
  function ports(channel: {
    postMessage: ReturnType<typeof vi.fn>;
    close: ReturnType<typeof vi.fn>;
    addEventListener: ReturnType<typeof vi.fn>;
    removeEventListener: ReturnType<typeof vi.fn>;
  }): AccountSessionPorts {
    return { reload: vi.fn(), openChannel: vi.fn((_name: string) => channel as never) };
  }

  it("reloads another tab on the session-specific broadcast", () => {
    let message: ((event: Event) => void) | undefined;
    const channel = {
      postMessage: vi.fn(), close: vi.fn(),
      addEventListener: vi.fn((kind: string, fn: (event: Event) => void) => { if (kind === "message") message = fn; }),
      removeEventListener: vi.fn(),
    };
    const sessionPorts = ports(channel);
    const stop = watchAccountSession(null, "session-1", sessionPorts);
    expect(sessionPorts.openChannel).toHaveBeenCalledWith(accountSessionChannel("session-1"));
    message?.(new MessageEvent("message", { data: { type: "account_switched", sessionId: "session-1" } }));
    expect(sessionPorts.reload).toHaveBeenCalledOnce();
    stop();
    expect(channel.close).toHaveBeenCalledOnce();
  });

  it("reloads on account_switched and account_left, but not on an ordinary drop", () => {
    for (const [reason, expected] of [["network", 0], ["account_switched", 1], ["account_left", 1]] as const) {
      let status: ((event: { closeReason?: string }) => void) | undefined;
      const connection = { onStatusChange: (fn: typeof status) => { status = fn; return () => {}; } };
      const sessionPorts: AccountSessionPorts = { reload: vi.fn(), openChannel: () => null };
      const stop = watchAccountSession(connection as never, "", sessionPorts);
      status?.({ closeReason: reason });
      expect(sessionPorts.reload).toHaveBeenCalledTimes(expected);
      stop();
    }
  });
});
