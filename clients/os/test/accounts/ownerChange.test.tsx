import { accountAccessFixture } from "../accountAccessFixture";
import { readTheBar } from "../readTheBar";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

// REPLACING A CLIENT ACCOUNT'S OWNER, ON THE PEOPLE TAB (client approval,
// step 2, Task C5). The engine's roster says who may (canTransfer,
// canReplaceOwner), `accountOwnerChangePreview` says what a change would do and
// send, and the screen offers those and nothing else. These tests answer the
// roster and the preview as the engine answers them and press what the person
// presses.

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { AccountsApp } = await import("../../src/apps/accounts/AccountsApp");
const { LocalAccountsSettingsStore } = await import("../../src/apps/accounts/settings");
const { accountRow, fakeConnection, openAccountTab, withSession } = await import("./harness");
const { accountRefusalSentence } = await import("../../src/apps/accounts/refusals");
const { SELF_ACCOUNT_ID } = await import("../../src/apps/accounts/rows");

type Conn = ReturnType<typeof fakeConnection>;

function memoryStore() {
  const bag = new Map<string, string>();
  return new LocalAccountsSettingsStore({
    getItem: (k: string) => bag.get(k) ?? null,
    setItem: (k: string, v: string) => void bag.set(k, v),
  });
}

async function openDetail(connection: Conn): Promise<HTMLElement> {
  h.connection = connection;
  render(withSession(<AccountsApp sectionId="accounts" navigate={vi.fn()} askContext={() => {}} store={memoryStore()} />));
  const row = await screen.findByText("Acme Consulting");
  await act(async () => { fireEvent.click(row.closest("button") as HTMLElement); });
  return openAccountTab("People");
}

const ada = { id: "ada", name: "Ada", email: "ada@example.test", role: "viewer", apps: [] };
const sam = { id: "sam", name: "Sam Staff", email: "sam@example.test", role: "developer", apps: [], primaryStaff: true, placedBy: "added" as const, placedByName: "Dana" };
const owner = accountAccessFixture().people[0]!;
// The primary owner outside the account: the roster lets him replace the owner and see its people.
const PRIMARY_OWNER = { actorRole: "", inAccount: false, canManageMembers: false, seesPeople: true, canTransfer: true, canReplaceOwner: true, clusterOwner: true };

const notices = [
  { to: { name: "Account owner", email: "owner@example.test" }, kind: "owner-replaced-previous", subject: "You are no longer the owner of Acme", text: "Your place is now Developer." },
  { to: { name: "Ada", email: "ada@example.test" }, kind: "owner-replaced-new", subject: "You now own Acme", text: "You are the owner of Acme.\nNobody else changed." },
];
const allowedWith = { allowed: true, refusal: "", rendered: true, notices };

function connectionFor(over: Parameters<typeof accountAccessFixture>[0] = {}, preview?: Parameters<typeof fakeConnection>[0] extends infer S ? S extends { ownerChangePreview?: infer P } ? P : never : never) {
  return fakeConnection({
    clientAccountsAll: [accountRow({ id: "a1" })],
    accountAccess: accountAccessFixture({ people: [owner, ada, sam], ...over }) as never,
    ...(preview === undefined ? {} : { ownerChangePreview: preview }),
  });
}
async function pick(label: string, name: string) {
  fireEvent.change(screen.getByRole("combobox", { name: label }), { target: { value: name } });
  fireEvent.click(await screen.findByRole("option", { name: new RegExp(name) }));
}
const press = (name: string | RegExp) => act(async () => { fireEvent.click(screen.getByRole("button", { name })); });
const writes = (conn: Conn) => conn.query.executeNamed.mock.calls.filter(([name]) => name === "accountAccessUpdate");
const previews = (conn: Conn) => conn.query.executeNamed.mock.calls.filter(([name]) => name === "accountOwnerChangePreview");

describe("replacing a client account's owner", () => {
  it("offers the primary owner both choices, the account's owner only a member, and somebody without canTransfer nothing", async () => {
    await openDetail(connectionFor(PRIMARY_OWNER));
    await press("Transfer ownership");
    const choices = screen.getByRole("radiogroup", { name: "New owner" });
    expect(within(choices).getByRole("radio", { name: "A member" }).getAttribute("aria-checked")).toBe("true");
    expect(within(choices).getByRole("radio", { name: "Invite a new owner" })).toBeTruthy();
  });
  it("offers the account's own owner only a member", async () => {
    await openDetail(connectionFor({ canReplaceOwner: false }));
    await press("Transfer ownership");
    expect(screen.queryByRole("radiogroup", { name: "New owner" })).toBeNull();
    expect(screen.queryByRole("radio", { name: "Invite a new owner" })).toBeNull();
    expect(screen.getByRole("combobox", { name: "New owner" })).toBeTruthy();
  });
  it("shows no control to somebody the roster does not let change the owner", async () => {
    await openDetail(connectionFor({ canTransfer: false, canReplaceOwner: false }));
    await screen.findByRole("list", { name: "Account members" });
    expect(screen.queryByRole("button", { name: "Transfer ownership" })).toBeNull();
  });
  it("lists the account's members as new owners without primary staff and without the owner", async () => {
    await openDetail(connectionFor(PRIMARY_OWNER));
    await press("Transfer ownership");
    fireEvent.change(screen.getByRole("combobox", { name: "New owner" }), { target: { value: "example" } });
    const options = (await screen.findAllByRole("option")).map(option => option.textContent ?? "");
    expect(options.some(label => label.includes("Ada"))).toBe(true);
    expect(options.some(label => label.includes("Sam Staff"))).toBe(false);
    expect(options.some(label => label.includes("Account owner"))).toBe(false);
  });
  it("loads the preview for a chosen member, shows both emails, and confirms with the revision", async () => {
    const conn = connectionFor(PRIMARY_OWNER, allowedWith as never);
    await openDetail(conn);
    await press("Transfer ownership");
    expect(screen.queryByRole("button", { name: /Make Ada the owner/ })).toBeNull();
    await pick("New owner", "Ada");
    const list = await screen.findByRole("list", { name: "Emails this will send" });
    expect(previews(conn)).toHaveLength(1);
    expect(previews(conn)[0]![1]).toContain('userId: "ada"');
    expect(previews(conn)[0]![1]).toContain('accountId: "a1"');
    const sent = within(list).getAllByRole("listitem");
    expect(sent).toHaveLength(2);
    expect(within(sent[0]!).getByText("You are no longer the owner of Acme")).toBeTruthy();
    expect(within(sent[0]!).getByText("Your place is now Developer.")).toBeTruthy();
    expect(within(sent[1]!).getByText("You now own Acme")).toBeTruthy();
    expect(within(sent[1]!).getByText(/You are the owner of Acme\.\s+Nobody else changed\./)).toBeTruthy();
    expect(screen.getByText("Ada becomes the owner of this account. Account owner becomes a developer. Account owner and Ada are told by email.")).toBeTruthy();
    expect(writes(conn)).toHaveLength(0);
    await readTheBar();
    await press("Make Ada the owner");
    await waitFor(() => expect(writes(conn)).toHaveLength(1));
    expect(writes(conn)[0]![1]).toContain('operation: "transfer"');
    expect(writes(conn)[0]![1]).toContain('userId: "ada"');
    expect(writes(conn)[0]![1]).toContain('revision: "revision-one"');
  });
  it("says 'You become a developer' to the owner who hands the account over", async () => {
    await openDetail(connectionFor({ canReplaceOwner: false }, { allowed: true, refusal: "", rendered: true, notices: [notices[1]!] } as never));
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText("Ada becomes the owner of this account. You become a developer. Ada is told by email.")).toBeTruthy();
  });
  it("shows a refused preview's sentence and no confirm", async () => {
    const refusal = "account_transfer_refused: this person's role belongs to another account";
    const conn = connectionFor(PRIMARY_OWNER, { allowed: false, refusal, rendered: true, notices: [] } as never);
    await openDetail(conn);
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText("The owner could not be changed that way.")).toBeTruthy();
    expect(screen.getByText(refusal)).toBeTruthy();
    await readTheBar();
    expect(screen.queryByRole("button", { name: /Make Ada the owner/ })).toBeNull();
    expect(screen.queryByRole("list", { name: "Emails this will send" })).toBeNull();
    expect(writes(conn)).toHaveLength(0);
  });
  it("says what the words are when the node has no renderer, instead of showing blanks", async () => {
    await openDetail(connectionFor(PRIMARY_OWNER, { allowed: true, refusal: "", rendered: false, notices: notices.map(n => ({ ...n, subject: "", text: "" })) } as never));
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect((await screen.findAllByText("The wording is not available from this node.")).length).toBe(2);
  });
  it("invites a new owner with the owner's role and the account's group, shows the link, and says the emails go at acceptance", async () => {
    const conn = connectionFor(PRIMARY_OWNER);
    conn.dispatcher.sendAndWait.mockResolvedValue({ identityAdminResult: { ok: true, errorCode: 0, invitationUrl: "https://identity.example.test/invitation?code=example", invitationEmailSent: true } });
    await openDetail(conn);
    await press("Transfer ownership");
    fireEvent.click(screen.getByRole("radio", { name: "Invite a new owner" }));
    fireEvent.change(screen.getByLabelText("New owner's email"), { target: { value: "newcomer@example.test" } });
    expect(screen.getByText(/the emails announcing it are sent then, not now/)).toBeTruthy();
    expect(screen.getByText(/newcomer@example.test is invited to own this account/)).toBeTruthy();
    expect(previews(conn)).toHaveLength(0);
    await readTheBar();
    await press("Invite newcomer@example.test");
    expect(await screen.findByText("https://identity.example.test/invitation?code=example")).toBeTruthy();
    expect(conn.dispatcher.sendAndWait.mock.calls[0]?.[0]).toMatchObject({ identityAdmin: { issueUserInvitation: { email: "newcomer@example.test", role: "viewer", groupIds: ["acct-a1"], accountId: "a1", accountRole: "owner" } } });
    // The roster is read again quietly, and the link is still there afterwards.
    await waitFor(() => expect(conn.query.executeNamed.mock.calls.filter(([name]) => name === "accountAccess").length).toBeGreaterThan(1));
    expect(screen.getByText("https://identity.example.test/invitation?code=example")).toBeTruthy();
  });
  it("shows a pending owner invitation with Withdraw to the primary owner and offers no second invitation", async () => {
    const conn = connectionFor({
      ...PRIMARY_OWNER, ownerInvitationPending: true,
      invitations: [{ id: "inv-owner", email: "newcomer@example.test", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"], accountRole: "owner" }],
    });
    conn.dispatcher.sendAndWait.mockResolvedValue({ identityAdminResult: { ok: true, errorCode: 0, message: "Invitation revoked." } });
    await openDetail(conn);
    expect(await screen.findByText(/waiting for newcomer@example.test/)).toBeTruthy();
    // Said once: Ownership draws it, the Invited list does not.
    expect(screen.queryByLabelText("Invited people")).toBeNull();
    await press("Transfer ownership");
    expect(screen.queryByRole("radio", { name: "Invite a new owner" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await press("Withdraw the invitation to newcomer@example.test");
    await readTheBar();
    await press("Withdraw invitation");
    await waitFor(() => expect(conn.dispatcher.sendAndWait).toHaveBeenCalledTimes(1));
    expect(conn.dispatcher.sendAndWait.mock.calls[0]![0]).toMatchObject({ identityAdmin: { revokeUserInvitation: { invitationId: "inv-owner" } } });
    expect(writes(conn).filter(([, call]) => String(call).includes("revokeInvitation"))).toHaveLength(0);
  });
  it("shows the account's own owner the pending invitation without Withdraw", async () => {
    await openDetail(connectionFor({
      canReplaceOwner: false, ownerInvitationPending: true,
      invitations: [{ id: "inv-owner", email: "newcomer@example.test", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"], accountRole: "owner" }],
    }));
    expect(await screen.findByText(/waiting for newcomer@example.test.*Only the cluster's owner can withdraw it/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Withdraw/ })).toBeNull();
  });
  it("gives a manager no 'Revoke invitation' on an owner invitation, and keeps it on any other", async () => {
    await openDetail(connectionFor({
      canTransfer: false, canReplaceOwner: false, ownerInvitationPending: true,
      invitations: [
        { id: "inv-owner", email: "newcomer@example.test", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"], accountRole: "owner" },
        { id: "inv-viewer", email: "viewer@example.test", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"], accountRole: "viewer" },
      ],
    }));
    expect(await screen.findByText("newcomer@example.test")).toBeTruthy();
    expect(screen.getAllByRole("button", { name: "Revoke invitation" })).toHaveLength(1);
  });
  it("says a transfer refusal as its sentence, with the engine's text under it", async () => {
    const raw = "account_transfer_refused: a client account's owner cannot be on the cluster's own staff";
    const conn = connectionFor(PRIMARY_OWNER, allowedWith as never);
    await openDetail(conn);
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    await screen.findByRole("list", { name: "Emails this will send" });
    const original = conn.query.executeNamed.getMockImplementation()!;
    conn.query.executeNamed.mockImplementation(async (name: string, filter: string) => {
      if (name === "accountAccessUpdate") throw new Error(`accountAccessUpdate: MemQL engine failed to execute query. Details: ${raw}`);
      return original(name, filter);
    });
    await readTheBar();
    await press("Make Ada the owner");
    expect(await screen.findByText("The owner could not be changed that way.")).toBeTruthy();
    expect(screen.getByText(/a client account's owner cannot be on the cluster's own staff/)).toBeTruthy();
    // The draft stays: the person can choose again.
    expect(screen.getByRole("button", { name: "Make Ada the owner" })).toBeTruthy();
  });
  it("words each owner-invitation and transfer code in the one refusal table", () => {
    for (const code of ["account_transfer_refused", "account_owner_invitation_refused", "account_owner_invitation_pending", "account_owner_invitation_existing_person", "account_invitation_lapsed", "account_invitation_refused"]) {
      expect(accountRefusalSentence(new Error(`accountAccessUpdate: MemQL engine failed to execute query. Details: ${code}: because`)), code).not.toBe("");
    }
  });
  it("lists everybody but the owner on the primary account, where the cluster's own owner moves", async () => {
    await openDetail(connectionForPrimary());
    await press("Transfer ownership");
    expect(screen.queryByRole("radiogroup", { name: "New owner" })).toBeNull();
    fireEvent.change(screen.getByRole("combobox", { name: "New owner" }), { target: { value: "example" } });
    const options = (await screen.findAllByRole("option")).map(option => option.textContent ?? "");
    expect(options.some(label => label.includes("Sam Staff"))).toBe(true);
  });
  // REVIEW R4, FINDING 2. The engine previews no transfer of the primary
  // account (the harness refuses it as the engine does, PRIMARY_PREVIEW_REFUSAL),
  // because that transfer is the cluster's own and sends nothing. So the
  // screen asks for no preview there and offers the confirm at once, with the
  // consequence stated, as main's direct transfer did.
  it("hands the primary account on with no preview, stating that the cluster's roles move and nobody is emailed", async () => {
    const conn = connectionForPrimary();
    await openDetail(conn);
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText("Ada becomes the cluster's owner and the owner of this account. Account owner becomes a developer. Nobody is emailed.")).toBeTruthy();
    expect(previews(conn)).toHaveLength(0);
    expect(screen.queryByText("What this would send could not be read.")).toBeNull();
    expect(screen.queryByRole("list", { name: "Emails this will send" })).toBeNull();
    expect(writes(conn)).toHaveLength(0);
    await readTheBar();
    await press("Make Ada the owner");
    await waitFor(() => expect(writes(conn)).toHaveLength(1));
    expect(writes(conn)[0]![1]).toContain('operation: "transfer"');
    expect(writes(conn)[0]![1]).toContain('userId: "ada"');
    expect(writes(conn)[0]![1]).toContain('accountId: "self"');
    expect(writes(conn)[0]![1]).toContain('revision: "revision-one"');
  });
  // Every cluster owner reads Owner on the primary account (the roster's
  // actorRole), so "You" is said by who the session is, never by that role.
  it("says 'You become a developer' on the primary account only to its owner, not to another cluster owner", async () => {
    await openDetail(connectionForPrimary({ ownerUserId: "me", people: [{ ...owner, id: "me" }, ada, sam] }));
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText("Ada becomes the cluster's owner and the owner of this account. You become a developer. Nobody is emailed.")).toBeTruthy();
    cleanup();
    await openDetail(connectionForPrimary());
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText(/Account owner becomes a developer/)).toBeTruthy();
    expect(screen.queryByText(/You become a developer/)).toBeNull();
  });
  it("says a client account's preview that could not be read, with Try again and no confirm", async () => {
    const conn = connectionFor(PRIMARY_OWNER, new Error("accountOwnerChangePreview: MemQL engine failed to execute query. Details: account_access_unavailable"));
    await openDetail(conn);
    await press("Transfer ownership");
    await pick("New owner", "Ada");
    expect(await screen.findByText("What this would send could not be read.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    await readTheBar();
    expect(screen.queryByRole("button", { name: /Make Ada the owner/ })).toBeNull();
    expect(writes(conn)).toHaveLength(0);
  });
});

function connectionForPrimary(over: Parameters<typeof accountAccessFixture>[0] = {}) {
  return fakeConnection({
    clientAccountsAll: [accountRow({ id: SELF_ACCOUNT_ID })],
    accountAccess: accountAccessFixture({ accountId: SELF_ACCOUNT_ID, primary: true, people: [owner, ada, sam], ...over }) as never,
  });
}
