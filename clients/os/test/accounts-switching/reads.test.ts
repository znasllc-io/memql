import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { Connection } from "@znasllc-io/memql-sdk-core/client";

import {
  myAccountsFromRow,
  sessionAccountsSupported,
  useMyAccounts,
} from "../../src/chrome/accounts/useMyAccounts";
import { switchAccount } from "../../src/chrome/accounts/switchAccount";
import type { ProfileAccess } from "../../src/modules/profile/access";

const useOsConnection = vi.hoisted(() => vi.fn());
vi.mock("../../src/live/connection", () => ({ useOsConnection }));

const ACCESS: ProfileAccess = {
  userId: "u-1",
  primaryEmail: "ada@example.test",
  role: "owner",
  roleName: "Owner",
  rank: 400,
  sessionAccountId: "self",
  sessionAccountSetBy: "default",
};

const ROW = {
  accounts: [
    { accountId: "self", name: "Primary", primary: true, role: "owner" },
    { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
  ],
  sessionAccountId: "self",
  sessionAccountSetBy: "default",
};

function connectionWith(executeNamed: ReturnType<typeof vi.fn>): Connection {
  return { query: { executeNamed } } as unknown as Connection;
}

describe("the shell's account read", () => {
  it("narrows the builtin's flattened node payload", () => {
    expect(myAccountsFromRow(ROW)).toEqual({
      accounts: [
        { accountId: "self", name: "Primary", primary: true, role: "owner" },
        { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
      ],
      sessionAccountId: "self",
      sessionAccountSetBy: "default",
    });
    expect(myAccountsFromRow({ ...ROW, accounts: [{ accountId: "self", role: "owner" }] }).accounts[0]).toMatchObject({ name: "self", primary: true });
    expect(() => myAccountsFromRow(null)).toThrow("no answer");
  });

  it("feature-detects the session fields rather than assuming an old engine has no accounts", () => {
    expect(sessionAccountsSupported(ACCESS)).toBe(true);
    expect(sessionAccountsSupported({ ...ACCESS, sessionAccountId: undefined, sessionAccountSetBy: undefined })).toBe(false);
    expect(sessionAccountsSupported({ ...ACCESS, sessionAccountSetBy: "" })).toBe(false);
  });

  it("reads once per connection and never calls an old engine", async () => {
    const executeNamed = vi.fn(async () => ({ single: () => ROW }));
    useOsConnection.mockReturnValue(connectionWith(executeNamed));
    const { result, rerender } = renderHook(({ access }) => useMyAccounts(access), { initialProps: { access: ACCESS } });
    await waitFor(() => expect(result.current.status).toBe("ready"));
    rerender({ access: { ...ACCESS } });
    expect(executeNamed).toHaveBeenCalledTimes(1);
    expect(executeNamed).toHaveBeenCalledWith("myAccounts", "builtin myAccounts()", { signal: expect.any(AbortSignal) });

    const old = { ...ACCESS, sessionAccountId: undefined, sessionAccountSetBy: undefined };
    executeNamed.mockClear();
    useOsConnection.mockReturnValue(null);
    const oldHook = renderHook(() => useMyAccounts(old));
    await waitFor(() => expect(oldHook.result.current.status).toBe("unsupported"));
    expect(executeNamed).not.toHaveBeenCalled();
  });

  it("can read the list again after a refused switch", async () => {
    const executeNamed = vi.fn(async (name: string) => {
      if (name === "myAccounts") return { single: () => ROW };
      throw new Error("accountSwitch: account_switch_refused: you are not in that account");
    });
    const connection = connectionWith(executeNamed);
    useOsConnection.mockReturnValue(connection);
    const { result } = renderHook(() => useMyAccounts(ACCESS));
    await waitFor(() => expect(result.current.status).toBe("ready"));

    let outcome;
    await act(async () => {
      outcome = await switchAccount(connection, "gone", { onRefused: result.current.reload });
    });
    expect(outcome).toMatchObject({ ok: false, refused: true });
    expect(executeNamed.mock.calls.filter(([name]) => name === "myAccounts")).toHaveLength(2);
  });

  it("quotes the account id as one MemQL string argument", async () => {
    const executeNamed = vi.fn(async () => ({ single: () => ({ accountId: "acme\"); mutation nope()", setBy: "chosen" }) }));
    const outcome = await switchAccount(connectionWith(executeNamed), "acme\"); mutation nope()");
    expect(outcome.ok).toBe(true);
    expect(executeNamed).toHaveBeenCalledWith(
      "accountSwitch", 'builtin accountSwitch(accountId: "acme\\\"); mutation nope()")', { signal: undefined },
    );
  });
});
