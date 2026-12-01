import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { Row } from "@znasllc-io/memql-sdk-core/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { readTheBar } from "../readTheBar";
import { chooseOption, openSelect, selectedLabel } from "../selectControl";
import { installSeededAccess, seededAccessFor } from "../seededAccess";
import { setEffectiveCapabilities } from "../../src/system/roles";

// ACCOUNTS > PEOPLE TO PLACE (client approval design 2026-11-28, step 4, D13):
// the cluster's owner places each person who is in no account, in the primary
// account or a client account at a role, or deactivates them. The list builtin
// is answered with the rows its handler answers (integrations/accounts,
// placement.go), the place builtin with `{placed: true}` or a refusal framed as
// the server frames one, and Deactivate through the identity admin surface the
// Users app's suspend uses. This suite presses what the owner presses and reads
// what the section says.

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { PlacementSection } = await import("../../src/apps/accounts/PlacementSection");
const { AccountsApp } = await import("../../src/apps/accounts/AccountsApp");
const { OS_REGISTRY } = await import("../../src/apps/registry");
const { sectionsFor } = await import("../../src/system/registry");
const { accountRow, rowsResult, withSession } = await import("./harness");
const { ACCOUNTS_START_SECTIONS, LocalAccountsSettingsStore, sanitizeAccountsSettings } = await import("../../src/apps/accounts/settings");
const { accountRefusalSentence } = await import("../../src/apps/accounts/refusals");

// One row per person, as accountlessPeople answers it: bare id, name, address,
// stored cluster role and whether they were on the day-one list.
const SAM: Row = { id: "sam", name: "Sam Ito", email: "sam@example.com", role: "user", listed: true };
const ADA: Row = { id: "ada", name: "Ada Park", email: "ada@example.com", role: "viewer", listed: false };

// The harness signs in as v1:identity:user:me; an account row names its owner bare.
const SELF = accountRow({ id: "self", name: "Our Studio", ownerUserId: "me" });
const MINE = accountRow({ id: "studio", name: "Studio Partners", ownerUserId: "me" });
const ACME = accountRow({ id: "acme", name: "Acme Consulting", ownerUserId: "dana" });
const OLD = accountRow({ id: "old", name: "Old Client", ownerUserId: "dana", status: "archived" });

/** The placement refusal the engine words, in the frames the server and the SDK put round it. */
function framed(call: string, refusal: string): Error {
  return new Error(`${call}: MemQL engine failed to execute query. Details: ${refusal}`);
}

/** A list read that never answers, standing for one still on its way. */
const PENDING = "pending" as const;
type Answer = Row[] | Error | typeof PENDING | Promise<Row[]>;

function connect({ people = [[SAM, ADA]], accounts = [SELF, MINE, ACME, OLD], place, suspend }: {
  /** Each read of the list takes the next answer; the last stands for every later read. */
  people?: Answer[];
  accounts?: Row[];
  /** A refusal for every place, or one outcome per place in turn ("placed" succeeds, "silent" answers no row). */
  place?: Error | (Error | "placed" | "silent")[];
  /** A refusal the identity admin surface answers instead of a success. */
  suspend?: string;
} = {}) {
  const answers = [...people];
  const places = Array.isArray(place) ? [...place] : null;
  const query = {
    accountlessPeople: vi.fn(async (_args?: Record<string, unknown>, _opts?: unknown) => {
      const next = answers.length > 1 ? answers.shift()! : answers[0]!;
      if (next === PENDING) return new Promise<never>(() => {});
      if (next instanceof Error) throw next;
      return rowsResult(await next);
    }),
    accountlessPlace: vi.fn(async (_args: { userId: string; accountId: string; role: string }) => {
      const outcome = places === null ? place : places.shift();
      if (outcome instanceof Error) throw outcome;
      return rowsResult(outcome === "silent" ? [] : [{ placed: true }]);
    }),
    clientAccountsAll: vi.fn(async (_args?: Record<string, unknown>, _opts?: unknown) => rowsResult(accounts)),
  };
  // The identity admin surface, answered as the engine answers it (a non-zero
  // code is a refusal; 7 is PERMISSION_DENIED).
  const dispatcher = {
    sendAndWait: vi.fn(async (_message: unknown, _signal?: unknown) => suspend === undefined
      ? { identityAdminResult: { ok: true, errorCode: 0, message: "Account suspended.", auditEventId: "v1:identity:auditEvent:a1" } }
      : { identityAdminResult: { ok: false, errorCode: 7, errorMessage: suspend, auditEventId: "v1:identity:auditEvent:a2" } }),
  };
  h.connection = { query, subscriptions: { subscribeGraph: () => () => {} }, dispatcher };
  return { query, dispatcher };
}

function mount() {
  return render(withSession(<PlacementSection />));
}

/** The list entry of one person, where their actions and their question stand. */
function entry(name: string): HTMLElement {
  const found = screen.getByText(name).closest("li");
  if (found === null) throw new Error(`${name} is not a list entry`);
  return found as HTMLElement;
}

async function press(button: HTMLElement) {
  await act(async () => {
    fireEvent.click(button);
  });
}

/** Opens one of a person's three actions and hands back the question it asks. */
async function ask(name: string, action: string): Promise<HTMLElement> {
  await press(within(entry(name)).getByRole("button", { name: action }));
  return screen.getByRole("group", { name: action });
}

beforeEach(() => {
  installSeededAccess("owner");
});
afterEach(() => {
  cleanup();
  installSeededAccess("owner");
  h.connection = null;
});

describe("Accounts > People to place", () => {
  it("lists each person by name, address and cluster role, with the three actions", async () => {
    const { query } = connect();
    mount();

    await screen.findByText("Sam Ito");
    const sam = within(entry("Sam Ito"));
    expect(sam.getByText("sam@example.com")).toBeTruthy();
    expect(sam.getByText("Member")).toBeTruthy();
    expect(sam.getByRole("button", { name: "Place Sam Ito in the primary account" }).textContent).toBe("Place in the primary account");
    expect(sam.getByRole("button", { name: "Place Sam Ito in a client account" }).textContent).toBe("Place in a client account");
    expect(sam.getByRole("button", { name: "Deactivate Sam Ito" }).textContent).toBe("Deactivate");
    const ada = within(entry("Ada Park"));
    expect(ada.getByText("ada@example.com")).toBeTruthy();
    expect(ada.getByText("Viewer")).toBeTruthy();
    expect(ada.getAllByRole("button")).toHaveLength(3);

    // The count is the settled list's, beside the heading.
    const heading = screen.getByRole("heading", { name: "People to place" });
    expect(heading.parentElement?.querySelector(".os-head-meta")?.textContent).toBe("2 waiting");
    expect(query.accountlessPeople).toHaveBeenCalledTimes(1);
    // Nothing is read for the client accounts until a person is placed in one.
    expect(query.clientAccountsAll).not.toHaveBeenCalled();
  });

  it("places a person in the primary account at the role chosen, saying it opens the account's shared work, then reads the list again", async () => {
    const { query } = connect({ people: [[SAM, ADA], [ADA]] });
    mount();
    await screen.findByText("Sam Ito");

    const question = await ask("Sam Ito", "Place Sam Ito in the primary account");
    // The act that asked says its question is open; the others stand as they were.
    const sam = within(entry("Sam Ito"));
    expect(sam.getByRole("button", { name: "Place Sam Ito in the primary account" }).getAttribute("aria-expanded")).toBe("true");
    expect(sam.getByRole("button", { name: "Deactivate Sam Ito" }).getAttribute("aria-expanded")).toBe("false");
    // It starts at the role their cluster role already gives, so confirming as
    // it stands changes nothing about what they hold.
    const role = within(question).getByRole("combobox", { name: "Role" });
    expect(selectedLabel(role)).toContain("Member");
    expect(within(question).getByText("Place Sam Ito in the primary account as Member? It opens the primary account's shared work to them.")).toBeTruthy();

    // Every role of the four is offered in the primary account.
    const options = within(openSelect(role)).getAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual(["Developer", "Admin", "Member", "Viewer"]);
    expect(options.some((o) => o.getAttribute("aria-disabled") === "true")).toBe(false);
    fireEvent.click(options[1]!);
    expect(within(question).getByText(
      "Place Sam Ito in the primary account as Admin? It opens the primary account's shared work to them. Their cluster role becomes Admin.",
    )).toBeTruthy();
    expect(query.accountlessPlace).not.toHaveBeenCalled();

    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    await waitFor(() => expect(query.accountlessPlace).toHaveBeenCalledTimes(1));
    expect(query.accountlessPlace.mock.calls[0]![0]).toEqual({ userId: "sam", accountId: "self", role: "admin" });

    // Placed: the list is read again, and Sam is no longer waiting.
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText("Sam Ito")).toBeNull());
    expect(screen.getByText("Ada Park")).toBeTruthy();
  });

  it("says a person is placed, and offers nothing more for them, while the list is read again", async () => {
    const { query } = connect({ people: [[SAM, ADA], PENDING] });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in the primary account");
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
    const sam = within(entry("Sam Ito"));
    expect(await sam.findByText("Placed")).toBeTruthy();
    expect(sam.queryAllByRole("button")).toHaveLength(0);
    expect(screen.queryByRole("group", { name: "Place Sam Ito in the primary account" })).toBeNull();
    // Ada is untouched.
    expect(within(entry("Ada Park")).getAllByRole("button")).toHaveLength(3);
  });

  it("asks nothing it cannot take back: a second press keeps the question, another act asks its own, and Cancel closes it placing nobody", async () => {
    const { query, dispatcher } = connect();
    mount();
    await screen.findByText("Sam Ito");
    await ask("Sam Ito", "Place Sam Ito in the primary account");
    // The second click of a double-click lands on the act that asked: the
    // question stays open.
    await press(within(entry("Sam Ito")).getByRole("button", { name: "Place Sam Ito in the primary account" }));
    expect(screen.getByRole("group", { name: "Place Sam Ito in the primary account" })).toBeTruthy();
    // Another act asks its own question in its place.
    const deactivate = await ask("Sam Ito", "Deactivate Sam Ito");
    expect(screen.queryByRole("group", { name: "Place Sam Ito in the primary account" })).toBeNull();
    await readTheBar();
    await press(within(deactivate).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("group", { name: "Deactivate Sam Ito" })).toBeNull();
    const sam = within(entry("Sam Ito"));
    expect(sam.getAllByRole("button")).toHaveLength(3);
    expect(sam.getAllByRole("button").every((b) => b.getAttribute("aria-expanded") === "false")).toBe(true);
    expect(query.accountlessPlace).not.toHaveBeenCalled();
    expect(dispatcher.sendAndWait).not.toHaveBeenCalled();
  });

  it("places a person in a client account chosen from the active client accounts, saying its owner is told, then reads the list again", async () => {
    const { query } = connect({ people: [[SAM], []] });
    mount();
    await screen.findByText("Sam Ito");

    const question = await ask("Sam Ito", "Place Sam Ito in a client account");
    // Nothing is offered to confirm before an account is chosen.
    expect(within(question).queryByRole("button", { name: "Place" })).toBeNull();
    const account = within(question).getByRole("combobox", { name: "Account" });
    await waitFor(() => expect(query.clientAccountsAll).toHaveBeenCalled());
    // The client accounts that can take a person: not the primary account,
    // which has its own action, and not an archived one.
    await waitFor(() => expect(within(openSelect(account)).queryByRole("option", { name: /Acme Consulting/ })).toBeTruthy());
    const offered = within(openSelect(account)).getAllByRole("option").map((o) => o.textContent ?? "");
    expect(offered.some((label) => label.includes("Our Studio"))).toBe(false);
    expect(offered.some((label) => label.includes("Old Client"))).toBe(false);
    expect(offered.some((label) => label.includes("Studio Partners"))).toBe(true);
    chooseOption(account, /Acme Consulting/);

    expect(within(question).getByText("Place Sam Ito in Acme Consulting as Member? Its owner is told by email, unless they are a primary person.")).toBeTruthy();
    chooseOption(within(question).getByRole("combobox", { name: "Role" }), "Viewer");
    expect(within(question).getByText("Place Sam Ito in Acme Consulting as Viewer? Its owner is told by email, unless they are a primary person.")).toBeTruthy();
    expect(query.accountlessPlace).not.toHaveBeenCalled();

    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    await waitFor(() => expect(query.accountlessPlace).toHaveBeenCalledTimes(1));
    expect(query.accountlessPlace.mock.calls[0]![0]).toEqual({ userId: "sam", accountId: "acme", role: "viewer" });
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("Everybody has an account.")).toBeTruthy();
  });

  it("offers Developer only for an account the viewer owns, and with Developer chosen offers only those accounts", async () => {
    const { query } = connect({ people: [[SAM], []] });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in a client account");
    const account = within(question).getByRole("combobox", { name: "Account" });
    const role = within(question).getByRole("combobox", { name: "Role" });
    await waitFor(() => expect(within(openSelect(account)).queryByRole("option", { name: /Acme Consulting/ })).toBeTruthy());

    // An account somebody else owns: Developer stays in the list, cannot be
    // chosen, and says why.
    chooseOption(account, /Acme Consulting/);
    const developerForAcme = within(openSelect(role)).getByRole("option", { name: /Developer/ });
    expect(developerForAcme.getAttribute("aria-disabled")).toBe("true");
    expect(developerForAcme.textContent).toContain("Only in accounts you own");
    fireEvent.click(developerForAcme);
    expect(selectedLabel(role)).toContain("Member");

    // An account the viewer owns says so in the list, and there Developer can be chosen.
    expect(within(openSelect(account)).getByRole("option", { name: /Studio Partners/ }).textContent).toContain("You own it");
    expect(within(openSelect(account)).getByRole("option", { name: /Acme Consulting/ }).textContent).not.toContain("You own it");
    chooseOption(account, /Studio Partners/);
    const developerForMine = within(openSelect(role)).getByRole("option", { name: /Developer/ });
    expect(developerForMine.getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(developerForMine);
    expect(within(question).getByText("Place Sam Ito in Studio Partners as Developer? You own it, so nobody is told.")).toBeTruthy();

    // With Developer chosen, an account somebody else owns cannot be chosen,
    // so the two choices never disagree.
    const acme = within(openSelect(account)).getByRole("option", { name: /Acme Consulting/ });
    expect(acme.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(acme);
    expect(selectedLabel(account)).toContain("Studio Partners");

    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    await waitFor(() => expect(query.accountlessPlace).toHaveBeenCalledTimes(1));
    expect(query.accountlessPlace.mock.calls[0]![0]).toEqual({ userId: "sam", accountId: "studio", role: "developer" });
  });

  it("tells nobody when the person placed owns the account", async () => {
    connect({ people: [[SAM]], accounts: [accountRow({ id: "samshop", name: "Sam's Shop", ownerUserId: "sam" })] });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in a client account");
    const account = within(question).getByRole("combobox", { name: "Account" });
    await waitFor(() => expect(within(openSelect(account)).queryByRole("option", { name: /Sam's Shop/ })).toBeTruthy());
    chooseOption(account, /Sam's Shop/);
    expect(within(question).getByText("Place Sam Ito in Sam's Shop as Member? They own it, so nobody is told.")).toBeTruthy();
    // It is not the reader's, so Developer is not theirs to give in it.
    expect(within(openSelect(within(question).getByRole("combobox", { name: "Role" }))).getByRole("option", { name: /Developer/ }).getAttribute("aria-disabled")).toBe("true");
  });

  it("deactivates a person with the reason given, through the Users app's suspend, then reads the list again", async () => {
    const { query, dispatcher } = connect({ people: [[SAM, ADA], [ADA]] });
    mount();
    await screen.findByText("Sam Ito");

    const question = await ask("Sam Ito", "Deactivate Sam Ito");
    expect(within(question).getByText("Deactivate Sam Ito? Their account is suspended and they leave this list. You can reactivate them in Users.")).toBeTruthy();
    // A deactivation carries its reason: the act stands once one is given.
    expect(within(question).queryByRole("button", { name: "Deactivate" })).toBeNull();
    fireEvent.change(within(question).getByLabelText("Reason"), { target: { value: "Left the company" } });

    await readTheBar();
    await press(within(question).getByRole("button", { name: "Deactivate" }));
    await waitFor(() => expect(dispatcher.sendAndWait).toHaveBeenCalledTimes(1));
    expect(dispatcher.sendAndWait.mock.calls[0]![0]).toMatchObject({
      identityAdmin: { setUserSuspended: { userId: "sam", suspended: true, reason: "Left the company" } },
    });
    expect(query.accountlessPlace).not.toHaveBeenCalled();
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText("Sam Ito")).toBeNull());
  });

  it("does not say everybody has an account when the answer names nobody it could read", async () => {
    connect({ people: [[{ name: "Somebody", email: "", role: "user" }]] });
    mount();
    expect(await screen.findByText("The people to place could not be read.")).toBeTruthy();
    expect(screen.getByText("The cluster's answer about the people to place could not be read.")).toBeTruthy();
    expect(screen.queryByText("Everybody has an account.")).toBeNull();
  });

  it("says when everybody has an account, with no count beside the heading", async () => {
    connect({ people: [[]] });
    mount();
    expect(await screen.findByText("Everybody has an account.")).toBeTruthy();
    const heading = screen.getByRole("heading", { name: "People to place" });
    expect(heading.parentElement?.querySelector(".os-head-meta")).toBeNull();
    expect(screen.queryAllByRole("listitem")).toHaveLength(0);
  });

  it("shows a refused placement in words with the cluster's own text under it, reads the list again, and offers to try again", async () => {
    const refusal = "account_placement_refused: only this account's owner can make somebody a Developer of it";
    const { query } = connect({ people: [[SAM]], place: framed("accountlessPlace", refusal) });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in the primary account");
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));

    expect(await within(question).findByText("Sam Ito was not placed.")).toBeTruthy();
    expect(within(question).getByText(refusal)).toBeTruthy();
    // The rows may have moved, so the list is read again; Sam is still
    // waiting, and the question stays where it was asked.
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
    expect(screen.getByRole("group", { name: "Place Sam Ito in the primary account" })).toBe(question);
    expect(await within(question).findByRole("button", { name: "Try again" })).toBeTruthy();
    expect(within(question).queryByRole("button", { name: "Place" })).toBeNull();
  });

  it("reads the list again after an act even while an earlier read is still on its way", async () => {
    // A refusal starts a read that is slow to answer; a place that then
    // succeeds must still be followed by a read made after it, not lost behind
    // the slow one, which saw the list before the place.
    let answerSlowRead: (rows: Row[]) => void = () => {};
    const slow = new Promise<Row[]>((resolve) => { answerSlowRead = resolve; });
    const refusal = framed("accountlessPlace", "account_placement_refused: this account's own group is not there yet, so a place in it would count for nothing; nothing was written, try again in a moment");
    const { query } = connect({ people: [[SAM], slow, []], place: [refusal, "placed"] });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in the primary account");
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    expect(await within(question).findByText("Sam Ito was not placed.")).toBeTruthy();
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));

    const again = await within(question).findByRole("button", { name: "Try again" });
    await readTheBar();
    await press(again);
    await waitFor(() => expect(query.accountlessPlace).toHaveBeenCalledTimes(2));
    expect(await within(entry("Sam Ito")).findByText("Placed")).toBeTruthy();
    // The slow read answers what it saw before the place; the read the place
    // asked for comes after it, and Sam is gone.
    await act(async () => { answerSlowRead([SAM]); });
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(3));
    expect(await screen.findByText("Everybody has an account.")).toBeTruthy();
  });

  it("does not report a place the cluster's answer does not say happened", async () => {
    const { query } = connect({ people: [[SAM]], place: ["silent"] });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in the primary account");
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    expect(await within(question).findByText("Sam Ito was not placed.")).toBeTruthy();
    expect(within(question).getByText("The cluster's answer about the placement could not be read.")).toBeTruthy();
    expect(within(entry("Sam Ito")).queryByText("Placed")).toBeNull();
    // Whatever happened, the list is read again, so it shows where Sam is.
    await waitFor(() => expect(query.accountlessPeople).toHaveBeenCalledTimes(2));
  });

  it("names what a refusal's code means when the refusal table knows it", async () => {
    const refusal = "account_owner_required: this account has no unambiguous owner";
    connect({ people: [[SAM]], place: framed("accountlessPlace", refusal) });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Place Sam Ito in a client account");
    const account = within(question).getByRole("combobox", { name: "Account" });
    await waitFor(() => expect(within(openSelect(account)).queryByRole("option", { name: /Acme Consulting/ })).toBeTruthy());
    chooseOption(account, /Acme Consulting/);
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Place" }));
    expect(await within(question).findByText("Sam Ito was not placed.")).toBeTruthy();
    expect(within(question).getByText("This account has no single owner yet.")).toBeTruthy();
    expect(within(question).getByText(refusal)).toBeTruthy();
  });

  it("shows a refused deactivation in words with the cluster's own text under it", async () => {
    const { dispatcher } = connect({ people: [[SAM]], suspend: "only an owner or admin can suspend an account" });
    mount();
    await screen.findByText("Sam Ito");
    const question = await ask("Sam Ito", "Deactivate Sam Ito");
    fireEvent.change(within(question).getByLabelText("Reason"), { target: { value: "Duplicate account" } });
    await readTheBar();
    await press(within(question).getByRole("button", { name: "Deactivate" }));
    expect(await within(question).findByText("Sam Ito was not deactivated.")).toBeTruthy();
    expect(within(question).getByText(/only an owner or admin can suspend an account/)).toBeTruthy();
    expect(dispatcher.sendAndWait).toHaveBeenCalledTimes(1);
  });

  it("says in words when the list cannot be read, with the cluster's own text, and reads it again on request", async () => {
    const refusal = "account_placement_refused: only the cluster's owner places people who are in no account";
    const { query } = connect({ people: [framed("accountlessPeople", refusal), [SAM]] });
    mount();
    expect(await screen.findByText("The people to place could not be read.")).toBeTruthy();
    expect(screen.getByText(refusal)).toBeTruthy();
    expect(screen.queryByText("Everybody has an account.")).toBeNull();
    await press(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Sam Ito")).toBeTruthy();
    expect(query.accountlessPeople).toHaveBeenCalledTimes(2);
  });

  it("is the owner's section: it is drawn only with read app:accounts/placement, and somebody who reaches it without the part is told who places people and nothing is read", async () => {
    const accounts = OS_REGISTRY.apps.find((app) => app.id === "accounts")!;
    expect(sectionsFor(accounts).find((s) => s.id === "placement")?.name).toBe("People to place");
    for (const role of ["developer", "admin"]) {
      installSeededAccess(role);
      expect(sectionsFor(accounts).map((s) => s.id)).not.toContain("placement");
    }
    // The owner's own set without the one `read` row: the section is not drawn.
    setEffectiveCapabilities(seededAccessFor("owner").filter((c) => !(c.verb === "read" && c.resource === "app:accounts/placement")));
    expect(sectionsFor(accounts).map((s) => s.id)).not.toContain("placement");
    expect(sectionsFor(accounts).map((s) => s.id)).toContain("accounts");

    const { query } = connect();
    mount();
    expect(screen.getByText("The cluster's owner places people who are in no account.")).toBeTruthy();
    await act(async () => { await Promise.resolve(); });
    expect(query.accountlessPeople).not.toHaveBeenCalled();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("is a place the owner goes to, not one Accounts opens on", () => {
    expect(ACCOUNTS_START_SECTIONS.map((s) => s.id)).not.toContain("placement");
    expect(sanitizeAccountsSettings({ version: 1, defaultSection: "placement", showArchived: false }).defaultSection).toBe("accounts");
  });

  it("is the section the Accounts app draws for it", async () => {
    const { query } = connect();
    const bag = new Map<string, string>();
    const store = new LocalAccountsSettingsStore({ getItem: (k: string) => bag.get(k) ?? null, setItem: (k: string, v: string) => void bag.set(k, v) });
    render(withSession(<AccountsApp sectionId="placement" navigate={vi.fn()} askContext={() => {}} store={store} />));
    expect(await screen.findByRole("heading", { name: "People to place" })).toBeTruthy();
    expect(await screen.findByText("Sam Ito")).toBeTruthy();
    expect(query.accountlessPeople).toHaveBeenCalledTimes(1);
  });
});

describe("the account refusal table", () => {
  it("reads a refusal inside the frame the server puts round an engine error", () => {
    expect(accountRefusalSentence(framed("accountAccessUpdate", "account_member_refused: x"))).toBe("You cannot make that change to this account's people.");
    expect(accountRefusalSentence(framed("accountlessPlace", "account_owner_required: this account has no unambiguous owner"))).toBe("This account has no single owner yet.");
    // Unframed, as before, and an ordinary failure keeps its own words.
    expect(accountRefusalSentence(new Error("accountAccess: account_access_refused: x"))).toBe("Only this account's owner or one of its managers can do that.");
    expect(accountRefusalSentence(framed("accountlessPlace", "account_placement_refused: this person is no longer waiting for an account"))).toBe("");
    expect(accountRefusalSentence(new Error("Read timeout: 30s"))).toBe("");
  });
});
