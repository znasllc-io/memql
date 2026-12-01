import { openSelect, selectedLabel } from "../selectControl";
import { readTheBar } from "../readTheBar";
import { screen, waitFor, within } from "@testing-library/react";
import type { Row } from "@znasllc-io/memql-sdk-core/client";
import { describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { UsersApp } = await import("../../src/apps/users/UsersApp");
const {
  accountRow,
  adminRefusal,
  fakeConnection,
  grantRow,
  groupRow,
  roleRow,
  withSession,
} = await import("./harness");
const { accountAccessFixture } = await import("../accountAccessFixture");
const { click, memoryStore, renderApp } = await import("./mount");
const { EMPTY_INVITE, domainMatch, groupsForAccount, inviteIsAnswered, stopForRefusal } = await import("../../src/apps/users/invite");
const { accountFromRow } = await import("../../src/apps/accounts/rows");
const { groupFromRow } = await import("../../src/apps/users/rows");

type Conn = ReturnType<typeof fakeConnection>;

const LADDER = [
  roleRow({ slug: "viewer", name: "Viewer", rank: 50, aliases: ["reader"] }),
  roleRow({ slug: "user", name: "Member", rank: 100, aliases: ["writer"] }),
  roleRow({ slug: "admin", name: "Admin", rank: 200 }),
  roleRow({ slug: "owner", name: "Owner", rank: 400 }),
];

const GRANTS = [
  grantRow("owner", "read", "principal"),
  grantRow("owner", "create", "principal"),
  grantRow("owner", "update", "principal"),
  grantRow("owner", "create", "admission"),
];

// The primary account, the one created with the cluster, and a client.
const PRIMARY = accountRow({ id: "self", name: "Znas" });
const ACME = accountRow({
  id: "acct-acme",
  name: "Acme",
  domain: "acme.com",
  domainStatus: "verified",
  domainVerifiedAt: "2026-09-01T00:00:00Z",
  joinOnDomain: true,
});

// Acme's own group, a custom group of Acme, a group of no account, and a
// custom group of another client.
const GROUPS = [
  groupRow({ id: "g-acme", name: "Acme", kind: "account", accountId: "acct-acme" }),
  groupRow({ id: "g-acme-reviewers", name: "Acme reviewers", kind: "custom", accountId: "acct-acme" }),
  groupRow({ id: "g-everyone", name: "Everyone", kind: "custom", accountId: "" }),
  groupRow({ id: "g-beta-team", name: "Beta team", kind: "custom", accountId: "acct-beta" }),
];

// What Acme's roster says about the person inviting: Acme gave them Admin.
const ACME_ADMIN = accountAccessFixture({ accountId: "acct-acme", actorRole: "admin", primary: false, canTransfer: false, canReplaceOwner: false }) as unknown as Row;

function seed(extra: Parameters<typeof fakeConnection>[0] = {}) {
  return fakeConnection({
    activeRoles: LADDER,
    activeCapabilities: GRANTS,
    clientAccountsAll: [PRIMARY, ACME],
    groupsAll: GROUPS,
    accountAccess: ACME_ADMIN,
    ...extra,
  });
}

async function openInvite(connection: Conn, role = "owner") {
  h.connection = connection;
  const view = renderApp(
    withSession(
      <UsersApp sectionId="people" navigate={() => {}} askContext={() => {}} store={memoryStore()} />,
      { role },
    ),
  );
  await click(await screen.findByRole("button", { name: "Invite" }));
  await screen.findByRole("heading", { name: "Invite somebody" });
  return view;
}

async function type(label: string, value: string): Promise<void> {
  const { act, fireEvent } = await import("@testing-library/react");
  const field = screen.getByLabelText(label);
  await act(async () => {
    fireEvent.change(field, { target: { value } });
  });
}

async function next(): Promise<void> {
  await readTheBar();
  await click(screen.getByRole("button", { name: "Next" }));
}

/** Choose an account on the Account stop, which moves on to Role. */
async function chooseAccount(name: RegExp): Promise<void> {
  await click(within(openSelect(screen.getByRole("combobox", { name: /The account they join/ }))).getByRole("option", { name }));
}

/** Who, then Account, to the Role stop: the primary account unless one is named. */
async function reachRoles(account: RegExp = /^Znas/) {
  const email = screen.queryByLabelText("Email address") as HTMLInputElement | null;
  if (email && !email.value) await type("Email address", "kit@example.com");
  await next();
  await chooseAccount(account);
}

/** On the primary account's Role stop, pick a rung of the cluster's ladder. */
async function pickRung(name: RegExp): Promise<void> {
  await click(within(openSelect(screen.getByRole("combobox", { name: /The role this invitation grants/ }))).getByRole("option", { name }));
}

/** The invitation the dispatcher was handed. */
function sentInvitation(connection: Conn): Record<string, unknown> {
  const message = connection.dispatcher.sendAndWait.mock.calls.at(-1)?.[0] as { identityAdmin?: { issueUserInvitation?: Record<string, unknown> } } | undefined;
  const invitation = message?.identityAdmin?.issueUserInvitation;
  if (!invitation) throw new Error("no invitation was sent");
  return invitation;
}

function issued(connection: Conn): void {
  connection.dispatcher.sendAndWait.mockResolvedValue({
    identityAdminResult: {
      ok: true,
      errorCode: 0,
      auditEventId: "v1:identity:auditEvent:a1",
      invitationUrl: "https://identity.example.com/invite/abc",
      emailSent: true,
    },
  });
}

// ===========================================================================
// THE DOMAIN MATCH
// ===========================================================================
// BOTH CONDITIONS, and neither is decoration: an UNVERIFIED domain proves
// nothing (the engine refuses `joinOnDomain` on one), and joining switched off
// means the client has asked for arrivals NOT to be placed.

describe("matching an address to a client", () => {
  const accounts = [
    accountFromRow(ACME),
    accountFromRow(
      accountRow({ id: "acct-b", name: "Beta", domain: "beta.com", domainStatus: "verifying", joinOnDomain: true }),
    ),
    accountFromRow(
      accountRow({ id: "acct-c", name: "Gamma", domain: "gamma.com", domainStatus: "verified", joinOnDomain: false }),
    ),
  ];

  it("matches a verified domain that takes people on it", () => {
    expect(domainMatch("kit@acme.com", accounts)?.id).toBe("acct-acme");
  });

  it("does not match an unproven domain", () => {
    expect(domainMatch("kit@beta.com", accounts)).toBeNull();
  });

  it("does not match a client who has joining switched off", () => {
    expect(domainMatch("kit@gamma.com", accounts)).toBeNull();
  });
});

// ===========================================================================
// THE RAIL'S MODEL (client approval, Task E1)
// ===========================================================================

describe("what the rail asks before it sends", () => {
  it("needs the address, the account and the role the account decides by", () => {
    const base = { ...EMPTY_INVITE, email: "kit@example.com" };
    expect(inviteIsAnswered(base)).toBe(false);
    expect(inviteIsAnswered({ ...base, accountId: "self" })).toBe(false);
    expect(inviteIsAnswered({ ...base, accountId: "self", role: "user" })).toBe(true);
    // A client account decides by the role it gives; its cluster role is viewer.
    expect(inviteIsAnswered({ ...base, accountId: "acct-acme", role: "user" })).toBe(false);
    expect(inviteIsAnswered({ ...base, accountId: "acct-acme", accountRole: "member" })).toBe(true);
  });

  it("offers an account's own custom groups and the groups of no account", () => {
    const offered = groupsForAccount("acct-acme", GROUPS.map(groupFromRow)).map((g) => g.id);
    expect(offered).toEqual(["g-acme-reviewers", "g-everyone"]);
  });

  it("lands each refusal on the stop that owns the value", () => {
    expect(stopForRefusal("", "identity admin: issuing an invitation: INVALID_ARGUMENT: identity admin: choose the account this person joins")).toBe("account");
    expect(stopForRefusal("", "identity admin: you can invite only into a role below your own in that account")).toBe("role");
    expect(stopForRefusal("", "identity admin: g-beta-team belongs to another account")).toBe("groups");
    expect(stopForRefusal("", "identity admin: only a manager of that client account can invite into its groups")).toBe("account");
    expect(stopForRefusal("", "identity admin: kit@ is not an email address")).toBe("who");
  });
});

// ===========================================================================
// THE RAIL
// ===========================================================================

describe("the Invite rail", () => {
  it("answers the Account stop from the address's domain, and says so", async () => {
    const view = await openInvite(seed());
    await type("Email address", "kit@acme.com");

    expect(await screen.findByText(/Acme's domain, and they take people on it/)).toBeTruthy();
    await waitFor(() => expect(screen.getByText(/Acme is chosen in Account/)).toBeTruthy());
    view.unmount();
  });

  it("does not offer Next on the Account stop until an account is chosen", async () => {
    const view = await openInvite(seed());
    await type("Email address", "kit@example.com");
    await next();

    const bar = () => screen.getByRole("group", { name: "What you can do with this" });
    expect(screen.getByRole("combobox", { name: /The account they join/ })).toBeTruthy();
    expect(within(bar()).queryByRole("button", { name: "Next" })).toBeNull();

    await chooseAccount(/^Znas/);
    // Choosing answers the stop and opens Role.
    expect(await screen.findByRole("combobox", { name: /The role this invitation grants/ })).toBeTruthy();
    view.unmount();
  });

  it("keeps the Head's action absent until the stops are answered", async () => {
    const view = await openInvite(seed());
    const bar = () => screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar()).queryByRole("button", { name: "Send invitation" })).toBeNull();

    await type("Email address", "kit@example.com");
    expect(within(bar()).queryByRole("button", { name: "Send invitation" })).toBeNull();

    await reachRoles();
    await pickRung(/^Member/);
    await next();

    await waitFor(() =>
      expect(within(bar()).getByRole("button", { name: "Send invitation" })).toBeTruthy(),
    );
    view.unmount();
  });

  it("offers on a client account exactly the roles below the inviter's own there", async () => {
    const view = await openInvite(seed());
    await reachRoles(/^Acme/);

    const trigger = await screen.findByRole("combobox", { name: /Role in the account/ });
    // Nothing is held yet, and the picker says what to do rather than naming
    // a role nobody chose.
    expect(selectedLabel(trigger)).toContain("Choose a role");
    const roles = openSelect(trigger);
    const offered = within(roles).getAllByRole("option").filter((option) => option.getAttribute("aria-disabled") !== "true").map((option) => option.textContent?.trim() ?? "");
    expect(offered).toEqual(["Member", "Viewer"]);
    // The roles at or above Admin are drawn, and not offered.
    expect(within(roles).getByRole("option", { name: /^Admin/ }).getAttribute("aria-disabled")).toBe("true");
    expect(within(roles).getByRole("option", { name: /^Developer/ }).getAttribute("aria-disabled")).toBe("true");
    view.unmount();
  });

  it("puts the account, its role and the groups on the wire", async () => {
    const connection = seed();
    issued(connection);
    const view = await openInvite(connection);
    await type("Email address", "kit@acme.com");
    // The domain chose Acme; the Account stop is answered.
    await next();
    await next();
    await click(within(openSelect(await screen.findByRole("combobox", { name: /Role in the account/ }))).getByRole("option", { name: /^Member/ }));

    // Groups: Acme's custom group and the group of no account. Acme's own
    // group is the account itself, and another client's group is not offered.
    const groups = screen.getByRole("combobox", { name: "Groups to join on acceptance" });
    await click(groups);
    const choices = screen.getByRole("listbox", { name: "Groups to join on acceptance choices" });
    expect(within(choices).getAllByRole("option").map((option) => option.querySelector("strong")?.textContent)).toEqual(["Acme reviewers", "Everyone"]);
    await click(within(choices).getByRole("option", { name: /Acme reviewers/ }));
    await next();
    await readTheBar();
    await click(screen.getByRole("button", { name: "Send invitation" }));

    await waitFor(() =>
      expect(sentInvitation(connection)).toEqual({
        email: "kit@acme.com",
        role: "viewer",
        ttlSeconds: 0,
        groupIds: ["g-acme-reviewers"],
        accountId: "acct-acme",
        accountRole: "member",
      }),
    );
    // The rail BECOMES the invited person's page, with the link shown once.
    expect(await screen.findByText(/shown once/)).toBeTruthy();
    view.unmount();
  });

  it("names the primary account and leaves the role there to the cluster role", async () => {
    const connection = seed();
    issued(connection);
    const view = await openInvite(connection);
    await reachRoles();
    await pickRung(/^Member/);
    await next();
    await readTheBar();
    await click(screen.getByRole("button", { name: "Send invitation" }));

    await waitFor(() =>
      expect(sentInvitation(connection)).toEqual({ email: "kit@example.com", role: "user", ttlSeconds: 0, accountId: "self", accountRole: "" }),
    );
    view.unmount();
  });

  it("lands a refusal at the stop that owns the value", async () => {
    const connection = seed();
    connection.dispatcher.sendAndWait.mockResolvedValue(
      adminRefusal("role_above_inviter: an inviter cannot grant above their own role"),
    );
    const view = await openInvite(connection);
    await type("Email address", "kit@example.com");
    await reachRoles();
    await pickRung(/^Member/);
    await next();
    await readTheBar(); await click(screen.getByRole("button", { name: "Send invitation" }));

    // The Role stop is where the refused value was entered; a refusal at the
    // bottom of a five-stop rail makes somebody re-read all five.
    const roleStop = await screen.findByText(/an inviter cannot grant above their own role/);
    expect(roleStop.closest("li")?.textContent).toContain("Role");
    view.unmount();
  });

  it("lands account_required on Account and account_invitation_role_refused on Role", async () => {
    for (const [refusal, stop] of [
      ["identity admin: choose the account this person joins", "Account"],
      ["identity admin: you can invite only into a role below your own in that account", "Role"],
    ] as const) {
      const connection = seed();
      connection.dispatcher.sendAndWait.mockResolvedValue(adminRefusal(refusal, stop === "Account" ? 3 : 7));
      const view = await openInvite(connection);
      await reachRoles();
      await pickRung(/^Member/);
      await next();
      await readTheBar(); await click(screen.getByRole("button", { name: "Send invitation" }));

      const landed = await screen.findByText(new RegExp(refusal.replace("identity admin: ", "")));
      expect(landed.closest("li")?.textContent).toContain(stop);
      view.unmount();
    }
  });

  it("renders the email gate's sentence where Invite would be", async () => {
    // An app that hides Invite with no account of itself reads as a missing
    // feature, and somebody looking for it has nowhere to find out why.
    h.connection = seed();
    const view = renderApp(
      withSession(
        <UsersApp sectionId="people" navigate={() => {}} askContext={() => {}} store={memoryStore()} />,
        { role: "owner", emailReady: false },
      ),
    );
    await screen.findByText("People");
    expect(screen.queryByRole("button", { name: "Invite" })).toBeNull();
    expect(screen.getByText(/needs a mailbox/)).toBeTruthy();
    view.unmount();
  });
});

// CAN A DEVELOPER ACTUALLY CLICK ADMIN? (memql#5236)
//
// The engine learned that a developer may invite an admin, and this app kept
// refusing it: rule 5 in assign.ts ran on both seams, pickers.tsx feeds
// `rungRefusal` straight to `disabled`, so the rung was drawn dashed and could
// not be clicked. The fix was live and unreachable, and nothing failed.
//
// assign.test.ts pins the RULE. This pins the SURFACE -- the real rail, the
// real ladder, the real picker, rendered under jsdom through this suite's own
// harness. It is the check that would have caught the shipped bug, and the one
// that was skipped: the browser could not reach it (CoreGate gates the desktop
// on inference, which a local k3d cluster cannot configure) and that was
// mistaken for the check being unavailable. It was available here all along.
describe("the rungs a developer is offered", () => {
  // developer holds create-on-admission and only READ on principal; admin
  // holds all four. That pair is the whole subject: rank says developer is
  // above admin, the grants say neither contains the other.
  const RUNGS = [
    roleRow({ slug: "viewer", name: "Viewer", rank: 50, aliases: ["reader"] }),
    roleRow({ slug: "user", name: "Member", rank: 100, aliases: ["writer"] }),
    roleRow({ slug: "admin", name: "Admin", rank: 200 }),
    roleRow({ slug: "developer", name: "Developer", rank: 300 }),
    roleRow({ slug: "owner", name: "Owner", rank: 400 }),
  ];
  const RUNG_GRANTS = [
    grantRow("owner", "read", "principal"),
    grantRow("owner", "create", "principal"),
    grantRow("owner", "update", "principal"),
    grantRow("owner", "delete", "principal"),
    grantRow("owner", "create", "admission"),
    grantRow("admin", "read", "principal"),
    grantRow("admin", "create", "principal"),
    grantRow("admin", "update", "principal"),
    grantRow("admin", "delete", "principal"),
    grantRow("admin", "create", "admission"),
    grantRow("developer", "read", "principal"),
    grantRow("developer", "create", "admission"),
  ];

  // The primary account is where a cluster role is given, so the ladder is
  // drawn once it is chosen (client approval, Task E1).
  function rungSeed() {
    return fakeConnection({ activeRoles: RUNGS, activeCapabilities: RUNG_GRANTS, clientAccountsAll: [PRIMARY] });
  }

  // BY SLUG, NOT BY ACCESSIBLE NAME. Each rung carries a RankMark whose
  // aria-label names the ACTOR's role as well as the rung's
  // (clients/os/src/kit/RankMark.tsx), so `getByRole("button", {name:/Admin/})`
  // matches every rung on the ladder when an admin is looking at it. The slug
  // span is the one text unique to its own rung.
  function rung(slug: string): HTMLElement {
    const labels: Record<string, string> = { owner: "Owner", admin: "Admin", developer: "Developer", user: "Member", viewer: "Viewer" };
    return within(openSelect(screen.getByRole("combobox", { name: /The role this invitation grants/ }))).getByRole("option", { name: new RegExp(`^${labels[slug]}`) });
  }

  it("offers admin to a developer, and the button is clickable", async () => {
    await openInvite(rungSeed(), "developer");
    await reachRoles();
    const admin = rung("admin");
    expect(admin.getAttribute("aria-disabled") === "true", "the admin rung must be clickable for a developer").toBe(false);
    expect(admin.title ?? "", "an offered rung carries no refusal sentence").toBe("");
  });

  it("still refuses owner to a developer -- the rank cap is untouched", async () => {
    await openInvite(rungSeed(), "developer");
    await reachRoles();
    const owner = rung("owner");
    expect(owner.getAttribute("aria-disabled") === "true").toBe(true);
    expect(owner.textContent).toMatch(/Transfer ownership/i);
  });

  it("still refuses a peer admin to an admin", async () => {
    await openInvite(rungSeed(), "admin");
    await reachRoles();
    expect(rung("admin").getAttribute("aria-disabled")).toBe("true");
  });

  it("a developer picking admin can send the invitation", async () => {
    const connection = rungSeed();
    await openInvite(connection, "developer");
    await type("Email address", "colleague@example.test");
    await reachRoles();
    await click(rung("admin"));
    // Picking the rung answers Role and opens Groups, which needs no answer.
    await next();
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Send invitation" })).toBeTruthy(),
    );
  });
});
