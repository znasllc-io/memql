import { useCallback, useEffect, useRef, useState } from "react";
import type { Connection } from "@znasllc-io/memql-sdk-core/client";

import { useOsConnection } from "../../live/connection";
import type { ProfileAccess } from "../../modules/profile/access";

/** One account the signed-in person may act in. */
export interface MyAccount {
  accountId: string;
  name: string;
  primary: boolean;
  role: string;
}

export interface MyAccountsData {
  accounts: MyAccount[];
  sessionAccountId: string;
  sessionAccountSetBy: string;
}

export type MyAccountsStatus = "reading" | "ready" | "failed" | "unsupported";

export interface MyAccountsController {
  status: MyAccountsStatus;
  /** Kept during a re-read so a refused choice does not blank the list. */
  value: MyAccountsData | null;
  error: string;
  /** Reads again. A refused switch calls this before showing the fresh list. */
  reload: () => Promise<void>;
}

function message(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/** Narrow the builtin's flattened row; an old or malformed answer is not a list. */
export function myAccountsFromRow(row: Record<string, unknown> | null): MyAccountsData {
  if (row === null) throw new Error("myAccounts returned no answer");
  const raw = row["accounts"];
  if (!Array.isArray(raw)) throw new Error("myAccounts returned no account list");
  const accounts: MyAccount[] = [];
  for (const value of raw) {
    if (value === null || typeof value !== "object" || Array.isArray(value)) continue;
    const candidate = value as Record<string, unknown>;
    const accountId = typeof candidate.accountId === "string" ? candidate.accountId.trim() : "";
    if (accountId === "") continue;
    accounts.push({
      accountId,
      name: typeof candidate.name === "string" && candidate.name.trim() !== "" ? candidate.name.trim() : accountId,
      primary: candidate.primary === true || accountId === "self",
      role: typeof candidate.role === "string" ? candidate.role.trim() : "",
    });
  }
  return {
    accounts,
    sessionAccountId: typeof row["sessionAccountId"] === "string" ? row["sessionAccountId"].trim() : "",
    sessionAccountSetBy: typeof row["sessionAccountSetBy"] === "string" ? row["sessionAccountSetBy"].trim() : "",
  };
}

/** The contract exists only when MyAccess actually reported its set-by field. */
export function sessionAccountsSupported(access: ProfileAccess | null): boolean {
  return typeof access?.sessionAccountSetBy === "string" && access.sessionAccountSetBy.trim() !== "";
}

export async function readMyAccounts(connection: Connection, signal?: AbortSignal): Promise<MyAccountsData> {
  const result = await connection.query.executeNamed("myAccounts", "builtin myAccounts()", { signal });
  return myAccountsFromRow(result.single());
}

/**
 * The shell's ONE account read per connection. SessionScope holds the returned
 * controller and shares it with the chooser, dock, phone and Profile, so four
 * surfaces cannot issue four copies of the same read or disagree about current.
 */
export function useMyAccounts(access: ProfileAccess | null): MyAccountsController {
  const connection = useOsConnection();
  const supported = sessionAccountsSupported(access);
  const [read, setRead] = useState<Omit<MyAccountsController, "reload">>({
    status: supported ? "reading" : "unsupported",
    value: null,
    error: "",
  });
  const sequence = useRef(0);
  const active = useRef<AbortController | null>(null);

  const reload = useCallback(async () => {
    if (!supported) {
      active.current?.abort();
      setRead({ status: "unsupported", value: null, error: "" });
      return;
    }
    if (connection === null) {
      setRead((held) => ({ status: "reading", value: held.value, error: "" }));
      return;
    }
    const mine = ++sequence.current;
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setRead((held) => ({ status: held.value === null ? "reading" : held.status, value: held.value, error: "" }));
    try {
      const value = await readMyAccounts(connection, controller.signal);
      if (sequence.current === mine && !controller.signal.aborted) setRead({ status: "ready", value, error: "" });
    } catch (error) {
      if (sequence.current !== mine || controller.signal.aborted) return;
      setRead((held) => ({ status: "failed", value: held.value, error: message(error) }));
    }
  }, [connection, supported]);

  useEffect(() => {
    void reload();
    return () => {
      sequence.current += 1;
      active.current?.abort();
    };
  }, [reload]);

  return { ...read, reload };
}
