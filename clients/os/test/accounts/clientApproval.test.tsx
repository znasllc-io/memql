import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { Row } from "@znasllc-io/memql-sdk-core/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { readTheBar } from "../readTheBar";
import { installSeededAccess } from "../seededAccess";

// ACCOUNTS > CLIENT APPROVAL (client approval design 2026-11-28, step 1): the
// cluster owner's one-time action, previewed and run. The two builtins are
// answered with the row the engine's handler answers
// (integrations/accounts/approval.go); this suite presses what the owner
// presses and reads what the section says.

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { ClientApprovalSection } = await import("../../src/apps/accounts/ClientApproval");
const { OS_REGISTRY } = await import("../../src/apps/registry");
const { sectionsFor } = await import("../../src/system/registry");
const { rowsResult, withSession } = await import("./harness");
const { ACCOUNTS_START_SECTIONS, sanitizeAccountsSettings } = await import("../../src/apps/accounts/settings");

const person = (id: string, name: string) => ({ id, name, email: `${id}@example.com` });
// The harness signs in as v1:identity:user:me, which the plan names bare.
const ME = person("me", "Morgan Lee");

function plan(over: Record<string, unknown> = {}): Row {
  return { kind: "clientApproval", done: false, completedAt: "", blocked: "", accounts: [], inNoAccount: [], ...over };
}

const ACCOUNTS = [
  { accountId: "acme", name: "Acme Consulting", ownerFrom: person("dana", "Dana Reyes"), ownerTo: ME, counted: [], placed: [], told: null },
  {
    accountId: "globex", name: "Globex", ownerFrom: null, ownerTo: null,
    counted: [{ ...person("jo", "Jo Park"), role: "viewer" }], placed: [person("lee", "Lee Chan")], told: person("gina", "Gina Ortiz"),
  },
];
const IN_NO_ACCOUNT = [person("sam", "Sam Ito")];

type Answer = Row | Error;

function connect(preview: Answer | Answer[], run: Answer = plan()) {
  const previews = Array.isArray(preview) ? [...preview] : [preview];
  const answer = (value: Answer) => {
    if (value instanceof Error) throw value;
    return rowsResult([value]);
  };
  const query = {
    // Each read takes the next answer, and the last one stands for every later read.
    clientApprovalPreview: vi.fn(async () => answer(previews.length > 1 ? previews.shift()! : previews[0]!)),
    clientApprovalRun: vi.fn(async (_args: { confirm: string }) => answer(run)),
  };
  h.connection = { query, subscriptions: { subscribeGraph: () => () => {} }, dispatcher: { sendAndWait: vi.fn() } };
  return query;
}

function mount() {
  return render(withSession(<ClientApprovalSection />));
}

function bar(): HTMLElement {
  return screen.getByRole("group", { name: "What you can do with this" });
}

async function press(name: string) {
  await act(async () => {
    fireEvent.click(within(bar()).getByRole("button", { name }));
  });
}

beforeEach(() => {
  installSeededAccess("owner");
});
afterEach(() => {
  cleanup();
  installSeededAccess("owner");
  h.connection = null;
});

describe("Accounts > Client approval", () => {
  it("before the run, says so, shows each account's changes and who stays in no client account, and runs only once confirmed", async () => {
    const ran = plan({ accounts: ACCOUNTS, inNoAccount: IN_NO_ACCOUNT });
    const query = connect(plan({ accounts: ACCOUNTS, inNoAccount: IN_NO_ACCOUNT }), ran);
    mount();

    expect(await screen.findByText("Client approval has not been run, so primary people reach only the client accounts they own or were added to.")).toBeTruthy();
    const acme = screen.getByRole("region", { name: "Acme Consulting" });
    expect(within(acme).getByText("Owner")).toBeTruthy();
    expect(within(acme).getByText("Moves from Dana Reyes to you. Dana Reyes stays in it as a Developer.")).toBeTruthy();
    const globex = screen.getByRole("region", { name: "Globex" });
    expect(within(globex).getByText("Starts to count")).toBeTruthy();
    expect(within(globex).getByText("Jo Park, Viewer")).toBeTruthy();
    expect(within(globex).getByText("Placed as Developer")).toBeTruthy();
    expect(within(globex).getByText("Lee Chan")).toBeTruthy();
    expect(within(globex).getByText("Will be told")).toBeTruthy();
    expect(within(globex).getByText("Gina Ortiz")).toBeTruthy();
    const nowhere = screen.getByRole("region", { name: "In no client account" });
    expect(within(nowhere).getByText("Sam Ito")).toBeTruthy();
    expect(within(bar()).getByText("Not run")).toBeTruthy();

    // The first press asks, restating the counts, and runs nothing.
    await press("Run client approval");
    expect(within(bar()).getByText(
      "Run client approval? 1 account moves to you, 1 place starts to count, 1 person is placed as a Developer and 1 owner is told. It runs once.",
    )).toBeTruthy();
    expect(query.clientApprovalRun).not.toHaveBeenCalled();
    await readTheBar();
    await press("Run client approval");
    await waitFor(() => expect(query.clientApprovalRun).toHaveBeenCalledTimes(1));
    expect(query.clientApprovalRun.mock.calls[0]![0]).toEqual({ confirm: "run" });

    // What was done, from the run's answer, and nothing left to press.
    expect(await screen.findByText("This is what client approval did.")).toBeTruthy();
    expect(within(screen.getByRole("region", { name: "Acme Consulting" })).getByText(
      "Moved from Dana Reyes to you. Dana Reyes stayed in it as a Developer.",
    )).toBeTruthy();
    expect(within(screen.getByRole("region", { name: "Globex" })).getByText("Started to count")).toBeTruthy();
    expect(within(screen.getByRole("region", { name: "Globex" })).getByText("Told")).toBeTruthy();
    expect(within(bar()).getByText("Done")).toBeTruthy();
    expect(within(bar()).queryAllByRole("button")).toHaveLength(0);
    expect(query.clientApprovalPreview).toHaveBeenCalledTimes(1);
  });

  it("asks nothing it cannot take back: Cancel leaves the plan as it was", async () => {
    const query = connect(plan({ accounts: ACCOUNTS }));
    mount();
    await screen.findByRole("region", { name: "Acme Consulting" });
    await press("Run client approval");
    await readTheBar();
    await act(async () => {
      fireEvent.click(within(bar()).getByRole("button", { name: "Cancel" }));
    });
    expect(within(bar()).getByRole("button", { name: "Run client approval" })).toBeTruthy();
    expect(within(bar()).queryByText(/It runs once\./)).toBeNull();
    expect(query.clientApprovalRun).not.toHaveBeenCalled();
  });

  it("when nothing would change, says so and still offers the run, which records the look", async () => {
    const query = connect(plan(), plan());
    mount();
    expect(await screen.findByText("Client approval has not been run, and nothing would change: running it records that this cluster was looked at.")).toBeTruthy();
    await press("Run client approval");
    expect(within(bar()).getByText("Run client approval? Nothing changes; the run records that this cluster was looked at. It runs once.")).toBeTruthy();
    await readTheBar();
    await press("Run client approval");
    expect(await screen.findByText("Client approval changed nothing.")).toBeTruthy();
    expect(query.clientApprovalRun).toHaveBeenCalledTimes(1);
  });

  it("after the run, a later visit says when it was run and offers nothing", async () => {
    connect(plan({ done: true, completedAt: "2026-11-29T18:00:00Z", inNoAccount: IN_NO_ACCOUNT }));
    mount();
    const on = new Date("2026-11-29T18:00:00Z").toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" });
    const state = await screen.findByText(`Done on ${on}`);
    expect(bar().contains(state)).toBe(true);
    expect(within(bar()).queryAllByRole("button")).toHaveLength(0);
    expect(within(screen.getByRole("region", { name: "In no client account" })).getByText("Sam Ito")).toBeTruthy();
    expect(screen.queryByText(/has not been run/)).toBeNull();
  });

  it("a blocked plan says its sentence and offers no run", async () => {
    const blocked = "The primary account names no active cluster owner, so nobody can be given a client account and nothing can be run.";
    const query = connect(plan({ blocked }));
    mount();
    expect(await screen.findByText(blocked)).toBeTruthy();
    expect(within(bar()).getByText("Cannot run")).toBeTruthy();
    expect(within(bar()).queryAllByRole("button")).toHaveLength(0);
    expect(query.clientApprovalRun).not.toHaveBeenCalled();
  });

  it("a refused run is said in the engine's words, and the plan is read again", async () => {
    const busy = new Error("client_approval_busy: another node is running client approval right now; nothing was done here, so look again in a moment");
    const query = connect([plan({ accounts: ACCOUNTS }), plan({ done: true, completedAt: "2026-11-29T18:00:00Z" })], busy);
    mount();
    await screen.findByRole("region", { name: "Acme Consulting" });
    await press("Run client approval");
    await readTheBar();
    await press("Run client approval");
    expect(await screen.findByText("Client approval was not run.")).toBeTruthy();
    expect(screen.getByText(busy.message)).toBeTruthy();
    await waitFor(() => expect(query.clientApprovalPreview).toHaveBeenCalledTimes(2));
    expect(await within(bar()).findByText(/^Done on /)).toBeTruthy();
  });

  it("is the owner's section: nobody else sees it, and somebody who reaches it is told who runs it and nothing is read", async () => {
    const accounts = OS_REGISTRY.apps.find((app) => app.id === "accounts")!;
    expect(sectionsFor(accounts).map((s) => s.id)).toContain("approval");
    for (const role of ["developer", "admin"]) {
      installSeededAccess(role);
      expect(sectionsFor(accounts).map((s) => s.id)).not.toContain("approval");
    }
    const query = connect(plan({ accounts: ACCOUNTS }));
    mount();
    expect(screen.getByText("The cluster owner runs client approval.")).toBeTruthy();
    await act(async () => { await Promise.resolve(); });
    expect(query.clientApprovalPreview).not.toHaveBeenCalled();
    expect(screen.queryByRole("group", { name: "What you can do with this" })).toBeNull();
  });

  it("is an act done once, not a place to open Accounts on", () => {
    expect(ACCOUNTS_START_SECTIONS.map((s) => s.id)).not.toContain("approval");
    expect(sanitizeAccountsSettings({ version: 1, defaultSection: "approval", showArchived: false }).defaultSection).toBe("accounts");
  });
});
