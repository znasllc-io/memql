import { accountAccessFixture } from "../accountAccessFixture";
import { rowsResult } from "./harness";
import { readTheBar } from "../readTheBar";
import { chooseOption } from "../selectControl";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown, opened: [] as unknown[] }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

// THE SHELL, replaced by a spy on the one act this band performs. The band's
// whole handoff is `openApp("users", "groups", { groupId })`, and the assertion
// worth making is that it dispatches THAT -- not that a window appeared.
vi.mock("../../src/chrome/state", async () => {
  const real = await vi.importActual<typeof import("../../src/chrome/state")>(
    "../../src/chrome/state",
  );
  return {
    ...real,
    useOsIfPresent: () => ({
      actions: {
        openApp: (appId: string, sectionId: string, payload?: Record<string, unknown>) =>
          h.opened.push({ appId, sectionId, payload }),
      },
    }),
  };
});

const { AccountsApp } = await import("../../src/apps/accounts/AccountsApp");
const { LocalAccountsSettingsStore } = await import("../../src/apps/accounts/settings");
const { accountRow, fakeConnection, openAccountTab, withSession } = await import("./harness");
const { accountRefusalSentence } = await import("../../src/apps/accounts/refusals");
const { AccountAccessEditor } = await import("../../src/apps/accounts/AccountAccessEditor");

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
  h.opened = [];
  render(
    withSession(
      <AccountsApp sectionId="accounts" navigate={vi.fn()} askContext={() => {}} store={memoryStore()} />,
    ),
  );
  const row = await screen.findByText("Acme Consulting");
  await act(async () => {
    fireEvent.click(row.closest("button") as HTMLElement);
  });
  return openAccountTab("People");
}

const ada = { id: "ada", name: "Ada", email: "ada@example.test", role: "viewer", apps: [] };
const grace = { id: "grace", name: "Grace", email: "grace@example.test", role: "viewer", apps: [] };
function connectionFor(over: Parameters<typeof accountAccessFixture>[0] = {}) {
  return fakeConnection({ clientAccountsAll: [accountRow({ id: "a1" })], accountAccess: accountAccessFixture(over) as never });
}
async function pick(label: string, name: string) {
  fireEvent.change(screen.getByRole("combobox", { name: label }), { target: { value: name } });
  fireEvent.click(await screen.findByRole("option", { name: new RegExp(name) }));
}

describe("account people management", () => {
  it("shows each member once with one owner and plain role labels", async () => {
    const state = accountAccessFixture();
    await openDetail(connectionFor({ people: [...state.people, ada] }));
    const members = await screen.findByRole("list", { name: "Account members" });
    expect(within(members).getAllByRole("listitem")).toHaveLength(2);
    expect(within(members).getByText("Owner")).toBeTruthy();
    expect(screen.queryByRole("combobox", { name: "Role for Account owner" })).toBeNull();
    expect(screen.getByRole("combobox", { name: "Role for Ada" }).textContent).toBe("Viewer");
  });
  it("keeps a batch selected when saving fails, then submits it atomically", async () => {
    const state = accountAccessFixture({ candidates: [ada, grace] });
    const conn = connectionFor(state);
    const read = conn.query.executeNamed.getMockImplementation()!;
    let fail = true;
    conn.query.executeNamed.mockImplementation(async (name, call) => {
      if (name !== "accountAccessUpdate") return read(name, call);
      if (fail) throw new Error("Access changed; refresh before retrying");
      return rowsResult([accountAccessFixture({ people: [...state.people, ada, grace], revision: "revision-two" }) as never]);
    });
    await openDetail(conn);
    await screen.findByText("Account owner");
    await pick("People", "Ada"); await pick("People", "Grace");
    chooseOption(screen.getByRole("combobox", { name: "Role for selected people" }), "Member");
    fireEvent.click(screen.getByRole("button", { name: "Add selected people" }));
    expect(await screen.findByText("Access changed; refresh before retrying")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Add selected people" }).hasAttribute("disabled")).toBe(false);
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Add selected people" }));
    await waitFor(() => expect(screen.getByRole("list", { name: "Account members" }).textContent).toContain("Grace"));
    const writes = conn.query.executeNamed.mock.calls.filter(([name]) => name === "accountAccessUpdate");
    expect(writes).toHaveLength(2);
    expect(writes[1]?.[1]).toContain('userIds: ["ada", "grace"]');
    expect(writes[1]?.[1]).toContain('role: "member"');
    expect(writes[1]?.[1]).toContain('revision: "revision-one"');
  });
  it("requires selecting a successor before the explicit transfer action", async () => {
    const state = accountAccessFixture();
    const conn = connectionFor({ people: [...state.people, ada] });
    await openDetail(conn); await screen.findByText("Account owner");
    fireEvent.click(screen.getByRole("button", { name: "Transfer ownership" }));
    // Nothing is offered to confirm until a successor is chosen and the engine's preview allows it.
    expect(screen.queryByRole("button", { name: /Make .* the owner/ })).toBeNull();
    await pick("New owner", "Ada");
    // The confirmation is answered in place, so it takes no press for a moment (DESIGN rule 12).
    const confirm = await screen.findByRole("button", { name: "Make Ada the owner" });
    await readTheBar();
    fireEvent.click(confirm);
    await waitFor(() => expect(conn.query.executeNamed.mock.calls.some(([name, call]) => name === "accountAccessUpdate" && call.includes('operation: "transfer"') && call.includes('userId: "ada"'))).toBe(true));
  });
  it("offers Edit apps to a staff developer the engine lets assign them", async () => {
    await openDetail(connectionFor({ actorRole: "developer", clusterOwner: false, assignsApps: true }));
    expect(await screen.findByRole("button", { name: "Edit apps" })).toBeTruthy();
  });
  it("hides Edit apps from a client's own owner, who may not assign them", async () => {
    await openDetail(connectionFor({ actorRole: "owner", clusterOwner: false, assignsApps: false }));
    await screen.findByRole("list", { name: "Account members" });
    expect(screen.queryByRole("button", { name: "Edit apps" })).toBeNull();
  });
  it("opens a custom group in Users", async () => {
    await openDetail(connectionFor({ groups: [{ id: "reviewers", name: "Reviewers", kind: "custom", apps: [], userIds: [] }] }));
    fireEvent.click(await screen.findByRole("button", { name: "Reviewers" }));
    expect(h.opened).toEqual([{ appId: "users", sectionId: "groups", payload: { groupId: "reviewers", accountId: "a1" } }]);
  });
  it("keeps a refusal distinct from an empty roster and allows retry", async () => {
    const conn = fakeConnection({ clientAccountsAll: [accountRow({ id: "a1" })], accountAccess: new Error("This account requires a manager") });
    await openDetail(conn);
    expect(await screen.findByText("This account requires a manager")).toBeTruthy();
    expect(screen.queryByRole("list", { name: "Account members" })).toBeNull();
    conn.query.executeNamed.mockResolvedValue(rowsResult([accountAccessFixture() as never]));
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Account owner")).toBeTruthy();
  });
  it("retains the invitation link when email delivery fails", async () => {
    const conn = connectionFor();
    conn.dispatcher.sendAndWait.mockResolvedValue({ identityAdminResult: { ok: true, errorCode: 0, invitationUrl: "https://identity.example.test/invitation?code=example", invitationEmailSent: false, invitationEmailError: "Mail is unavailable" } });
    await openDetail(conn); await screen.findByText("Account owner");
    fireEvent.change(screen.getByLabelText("Invite by email"), { target: { value: "new@example.test" } });
    fireEvent.click(screen.getByRole("button", { name: "Invite" }));
    expect(await screen.findByText("Mail is unavailable")).toBeTruthy();
    expect(screen.getByText("https://identity.example.test/invitation?code=example")).toBeTruthy();
    expect(conn.dispatcher.sendAndWait.mock.calls[0]?.[0]).toMatchObject({ identityAdmin: { issueUserInvitation: { role: "viewer", groupIds: ["acct-a1"] } } });
  });
});

// WHERE THE READER STANDS IN A CLIENT ACCOUNT (client approval, step 1). The
// roster carries five flags the engine computed for this reader (inAccount,
// canManageMembers, seesPeople, canTransfer, assignsApps;
// component/memql/account_access.go, roster), and the screen offers exactly
// what they say: a primary person outside a client account no longer manages
// its people (D14), and a primary person inside it is shown how they came in.
describe("a client account, read by primary staff", () => {
  const pat = (over: Record<string, unknown>) => ({ id: "pat", name: "Pat", email: "pat@example.test", role: "developer", apps: [], primaryStaff: true, ...over });
  const rowOf = async (name: string) => {
    const members = await screen.findByRole("list", { name: "Account members" });
    return within(members).getByText(name).closest('[role="listitem"]') as HTMLElement;
  };

  it.each([
    ["added", { placedBy: "added", placedByName: "Grace" }, "Added by Grace"],
    ["transfer", { placedBy: "transfer" }, "Stayed when ownership was handed over"],
    ["creator", { placedBy: "creator" }, "Created this account"],
    ["boundary", { placedBy: "boundary" }, "Counted or placed when client approval was run"],
  ])("says a primary person placed by %s how they came in", async (_origin, over, sentence) => {
    const state = accountAccessFixture();
    await openDetail(connectionFor({ people: [...state.people, pat(over)] }));
    expect(within(await rowOf("Pat")).getByText(sentence)).toBeTruthy();
  });

  it("says Owner once on a primary person who owns the account", async () => {
    // The role already says it; a second "Owner" beside it would say it twice
    // (DESIGN rule 7).
    await openDetail(connectionFor({ ownerUserId: "pat", people: [pat({ role: "owner", placedBy: "owner" })] }));
    const row = await rowOf("Pat");
    expect(within(row).getAllByText("Owner")).toHaveLength(1);
  });

  it("gives a client's own person no line about how they came in", async () => {
    const state = accountAccessFixture();
    await openDetail(connectionFor({ people: [...state.people, ada] }));
    const row = await rowOf("Ada");
    expect(row.textContent).not.toMatch(/Added by|Stayed when|Created this account|client approval/);
  });

  it("shows somebody outside who can only set apps the apps control and one sentence", async () => {
    await openDetail(connectionFor({
      actorRole: "", inAccount: false, canManageMembers: false, seesPeople: false, canTransfer: false,
      clusterOwner: false, assignsApps: true, people: [], candidates: [], groups: [], invitations: [],
    }));
    expect(await screen.findByRole("button", { name: "Edit apps" })).toBeTruthy();
    expect(screen.getByText("This account has not added you. You can set which apps it may use; its owner or a manager adds people.")).toBeTruthy();
    expect(screen.queryByRole("list", { name: "Account members" })).toBeNull();
    expect(screen.queryByText("No people in this group yet.")).toBeNull();
    expect(screen.queryByRole("button", { name: "Add selected people" })).toBeNull();
    expect(screen.queryByLabelText("Invite by email")).toBeNull();
    expect(screen.queryByRole("button", { name: "Create group" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Transfer ownership" })).toBeNull();
  });

  it("does not tell somebody the account placed below its managers that it has not added them", async () => {
    await openDetail(connectionFor({
      actorRole: "viewer", inAccount: true, canManageMembers: false, seesPeople: false, canTransfer: false,
      clusterOwner: false, assignsApps: true, people: [], candidates: [], groups: [], invitations: [],
    }));
    expect(await screen.findByText("You can set which apps it may use; its owner or a manager adds people.")).toBeTruthy();
    expect(screen.queryByText(/has not added you/)).toBeNull();
  });

  it("offers somebody outside no apps act on one of its custom groups", async () => {
    h.connection = connectionFor({
      actorRole: "", inAccount: false, canManageMembers: false, seesPeople: false, canTransfer: false,
      clusterOwner: false, assignsApps: true, people: [], candidates: [], groups: [], invitations: [],
    });
    render(withSession(<AccountAccessEditor accountId="a1" groupId="reviewers" />));
    expect(await screen.findByText("This account has not added you. Its owner or a manager adds people.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Assign apps to group" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Edit apps" })).toBeNull();
  });

  it("shows the cluster owner outside the people, read-only, and the transfer control", async () => {
    const state = accountAccessFixture();
    await openDetail(connectionFor({
      actorRole: "", inAccount: false, canManageMembers: false, seesPeople: true, canTransfer: true,
      clusterOwner: true, assignsApps: true, people: [...state.people, ada], candidates: [grace],
      groups: [{ id: "reviewers", name: "Reviewers", kind: "custom", apps: [], userIds: [] }],
      invitations: [{ id: "inv-1", email: "new@example.test", expiresAt: "2030-01-01T00:00:00Z", groupIds: ["acct-a1"] }],
    }));
    const members = await screen.findByRole("list", { name: "Account members" });
    expect(within(members).getAllByRole("listitem")).toHaveLength(2);
    expect(screen.queryByRole("combobox", { name: "Role for Ada" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove Ada" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Apps" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add selected people" })).toBeNull();
    expect(screen.queryByLabelText("Invite by email")).toBeNull();
    expect(screen.queryByRole("button", { name: "Create group" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Revoke invitation" })).toBeNull();
    expect(screen.getByText("new@example.test")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Reviewers" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Transfer ownership" })).toBeTruthy();
  });

  // NO FALLBACK TO THE ROLE (final fix wave; CLAUDE.md, "Pre-release -- no
  // backwards-compat shims"). The engine always sends the reader's four flags;
  // a roster without them is an incomplete answer, said as one, and never
  // read by the role the account gave the reader, which is how a stale shell
  // used to offer an owner the controls of every manager.
  it("refuses a roster that does not say where the reader stands, instead of guessing from the role", async () => {
    const { inAccount: _in, canManageMembers: _manages, seesPeople: _sees, canTransfer: _transfer, ...noFlags } = accountAccessFixture({ people: [...accountAccessFixture().people, ada] });
    await openDetail(fakeConnection({ clientAccountsAll: [accountRow({ id: "a1" })], accountAccess: noFlags as never }));
    expect(await screen.findByText("Account access returned an incomplete answer.")).toBeTruthy();
    expect(screen.queryByRole("list", { name: "Account members" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Transfer ownership" })).toBeNull();
    expect(screen.queryByLabelText("Invite by email")).toBeNull();
  });

  it("offers the transfer on canTransfer, not on the owner role", async () => {
    await openDetail(connectionFor({ actorRole: "owner", canTransfer: false }));
    await screen.findByRole("list", { name: "Account members" });
    expect(screen.queryByRole("button", { name: "Transfer ownership" })).toBeNull();
  });

  it("says an access refusal in words, with the server's own sentence under it", async () => {
    const message = "accountAccess: account_access_refused: this client account has not added you; its owner or one of its managers can";
    await openDetail(fakeConnection({ clientAccountsAll: [accountRow({ id: "a1" })], accountAccess: new Error(message) }));
    expect(await screen.findByText("Only this account's owner or one of its managers can do that.")).toBeTruthy();
    expect(screen.getByText(message)).toBeTruthy();
  });

  it("says a membership refusal in words, with the server's own sentence under it", async () => {
    const state = accountAccessFixture({ candidates: [ada] });
    const conn = connectionFor(state);
    const read = conn.query.executeNamed.getMockImplementation()!;
    const message = "accountAccessUpdate: account_member_refused: you can manage only roles below your own; transfer ownership separately";
    conn.query.executeNamed.mockImplementation(async (name, call) => {
      if (name === "accountAccessUpdate") throw new Error(message);
      return read(name, call);
    });
    await openDetail(conn);
    await screen.findByText("Account owner");
    await pick("People", "Ada");
    fireEvent.click(screen.getByRole("button", { name: "Add selected people" }));
    expect(await screen.findByText("You cannot make that change to this account's people.")).toBeTruthy();
    expect(screen.getByText(message)).toBeTruthy();
  });

  it("keeps the three account refusals' sentences in one place, and invents none", () => {
    expect(accountRefusalSentence(new Error("accountAccess: account_access_refused: x"))).toBe("Only this account's owner or one of its managers can do that.");
    expect(accountRefusalSentence(new Error("accountAccessUpdate: account_member_refused: x"))).toBe("You cannot make that change to this account's people.");
    expect(accountRefusalSentence(new Error("updateClientAccount: account_domain_join_refused: x"))).toBe("Only a manager of this account can turn on joining by domain.");
    expect(accountRefusalSentence(new Error("account_something_new: the cluster said this"))).toBe("");
    expect(accountRefusalSentence(new Error("Read timeout: 30s"))).toBe("");
  });
});
