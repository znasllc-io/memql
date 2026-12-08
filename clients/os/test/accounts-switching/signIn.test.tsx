import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => h.connection }));

import { SetupFactsScope } from "../../src/apps/setup/SetupFactsScope";
import { SessionProvider, type SessionFacts } from "../../src/chrome/access";
import { CoreGate } from "../../src/chrome/CoreGate";
import { accountSessionPorts } from "../../src/chrome/accounts/switchAccount";
import type { MyAccountsController } from "../../src/chrome/accounts/useMyAccounts";
import { DesktopAccessScope } from "../../src/chrome/desktopAccessContext";
import { UNKNOWN_RUNTIME_CONFIG, type OsRuntimeConfig } from "../../src/cluster/config";
import { fakeConnection, rowsResult } from "../cluster/harness";
import { installSeededAccess } from "../seededAccess";
import { readiness, withOs } from "../setup/harness";

const ACCOUNTS = [
  { accountId: "self", name: "Primary", primary: true, role: "owner" },
  { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
];
const DESK = <p data-testid="account-desk">the desk</p>;

function accountRead(setBy = "default", accounts = ACCOUNTS): MyAccountsController {
  return {
    status: "ready",
    value: { accounts, sessionAccountId: "self", sessionAccountSetBy: setBy },
    error: "",
    reload: vi.fn(async () => {}),
  };
}

function mountGate({
  controller = accountRead(),
  setBy = "default",
  config = UNKNOWN_RUNTIME_CONFIG,
  onSignOut = vi.fn(),
  executeNamed = vi.fn(async () => rowsResult([{ accountId: "self", setBy: "chosen" }])),
}: {
  controller?: MyAccountsController;
  setBy?: string;
  config?: OsRuntimeConfig;
  onSignOut?: () => void;
  executeNamed?: ReturnType<typeof vi.fn>;
} = {}) {
  const connection = fakeConnection({ passkeysForSelf: [] });
  Object.assign(connection.query, { executeNamed });
  h.connection = connection;
  const facts: SessionFacts = {
    access: {
      userId: "u-1", primaryEmail: "ada@example.test", role: "owner", roleName: "Owner", rank: 400,
      sessionId: "session-1", sessionAccountId: "self", ...(setBy === "old" ? {} : { sessionAccountSetBy: setBy }),
    },
    config,
    accounts: controller,
    ladderLoaded: true,
    readiness: readiness(true, []),
  };
  render(<SessionProvider value={facts}><SetupFactsScope><DesktopAccessScope>
    {withOs(<CoreGate onSignOut={onSignOut}>{DESK}</CoreGate>, "owner")}
  </DesktopAccessScope></SetupFactsScope></SessionProvider>);
  return { controller, onSignOut, executeNamed };
}

afterEach(() => {
  cleanup();
  h.connection = null;
  vi.restoreAllMocks();
  installSeededAccess("owner");
});

describe("the sign-in account choice", () => {
  it("preselects the default and Continue confirms it before entry", async () => {
    const reload = vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    const { executeNamed } = mountGate();
    expect(await screen.findByRole("heading", { name: "Choose an account" })).toBeTruthy();
    expect(screen.queryByTestId("account-desk")).toBeNull();
    expect(screen.getByText("Primary").closest("button")?.getAttribute("aria-pressed")).toBe("true");
    expect(screen.getByText("Default")).toBeTruthy();
    expect(screen.getByText("Primary account")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    await waitFor(() => expect(executeNamed).toHaveBeenCalledWith(
      "accountSwitch", 'builtin accountSwitch(accountId: "self")', { signal: undefined },
    ));
    expect(reload).toHaveBeenCalledOnce();
    expect(screen.queryByTestId("account-desk")).toBeNull();
  });

  it("changes the selection and Enter continues", async () => {
    const executeNamed = vi.fn(async () => rowsResult([{ accountId: "acme", setBy: "chosen" }]));
    vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    mountGate({ executeNamed });
    fireEvent.click(await screen.findByText("Acme"));
    const button = screen.getByRole("button", { name: "Continue" });
    fireEvent.keyDown(button, { key: "Enter" });
    await waitFor(() => expect(executeNamed).toHaveBeenCalledWith(
      "accountSwitch", 'builtin accountSwitch(accountId: "acme")', { signal: undefined },
    ));
  });

  it("Enter on an account row continues with THAT account", async () => {
    const executeNamed = vi.fn(async () => rowsResult([{ accountId: "acme", setBy: "chosen" }]));
    vi.spyOn(accountSessionPorts, "reload").mockImplementation(() => {});
    mountGate({ executeNamed });
    fireEvent.keyDown(await screen.findByText("Acme"), { key: "Enter" });
    await waitFor(() => expect(executeNamed).toHaveBeenCalledWith(
      "accountSwitch", 'builtin accountSwitch(accountId: "acme")', { signal: undefined },
    ));
    expect(executeNamed).toHaveBeenCalledOnce();
  });

  it("never shows for one account, a chosen session, a door session, or an old engine", async () => {
    const cases = [
      accountRead("default", ACCOUNTS.slice(0, 1)),
      accountRead("chosen"),
      accountRead("door"),
    ];
    for (const controller of cases) {
      cleanup();
      mountGate({ controller, setBy: controller.value?.sessionAccountSetBy });
      expect(await screen.findByTestId("account-desk")).toBeTruthy();
      expect(screen.queryByRole("heading", { name: "Choose an account" })).toBeNull();
    }
    cleanup();
    mountGate({ controller: { status: "unsupported", value: null, error: "", reload: vi.fn(async () => {}) }, setBy: "old" });
    expect(await screen.findByTestId("account-desk")).toBeTruthy();
  });

  it("re-reads after a refusal and leaves the person at the list", async () => {
    const executeNamed = vi.fn(async () => { throw new Error("account_switch_refused: no longer active"); });
    const { controller } = mountGate({ executeNamed });
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    expect(await screen.findByText("That account is no longer available. Choose one still listed.")).toBeTruthy();
    expect(controller.reload).toHaveBeenCalledOnce();
    expect(screen.queryByTestId("account-desk")).toBeNull();
  });

  it("shows only the front-door sentence and Sign out to an outsider", async () => {
    const onSignOut = vi.fn();
    mountGate({
      onSignOut,
      config: { ...UNKNOWN_RUNTIME_CONFIG, account: { id: "other", reservedName: "memql.other.test" } },
    });
    expect(await screen.findByText("You are not a member of the account that serves this front door.")).toBeTruthy();
    expect(screen.queryByTestId("account-desk")).toBeNull();
    expect(screen.queryByRole("heading", { name: "Choose an account" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(onSignOut).toHaveBeenCalledOnce();
  });
});
