import { openSelect } from "../selectControl";
import { screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { installSeededAccess, seededAccessFor } from "../seededAccess";
import { setEffectiveCapabilities, type EffectiveCapability } from "../../src/system/roles";

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { UsersApp } = await import("../../src/apps/users/UsersApp");
const {
  accountRow,
  adminOk,
  adminRefusal,
  fakeConnection,
  grantRow,
  groupRow,
  membershipRow,
  roleRow,
  userRow,
  withSession,
} = await import("./harness");
const { click, memoryStore, renderApp } = await import("./mount");

type Conn = ReturnType<typeof fakeConnection>;

const LADDER = [
  roleRow({ slug: "viewer", name: "Viewer", rank: 50, aliases: ["reader"] }),
  roleRow({ slug: "user", name: "Member", rank: 100, aliases: ["writer"] }),
  roleRow({ slug: "admin", name: "Admin", rank: 200 }),
  roleRow({ slug: "developer", name: "Developer", rank: 300 }),
  roleRow({ slug: "owner", name: "Owner", rank: 400 }),
  roleRow({ slug: "acme-lead", name: "Acme lead", rank: 120, predefined: false, accountId: "acct-acme" }),
];

const GRANTS = [
  // owner: everything on principal, and the role verbs.
  grantRow("owner", "read", "principal"),
  grantRow("owner", "create", "principal"),
  grantRow("owner", "update", "principal"),
  grantRow("owner", "delete", "principal"),
  grantRow("owner", "update", "group"),
  grantRow("owner", "create", "admission"),
  // admin: people authority, minus delete.
  grantRow("admin", "read", "principal"),
  grantRow("admin", "create", "principal"),
  grantRow("admin", "update", "principal"),
  grantRow("admin", "update", "group"),
  grantRow("admin", "create", "admission"),
  // developer: reads the roster and invites, and manages nobody (memql#4917).
  grantRow("developer", "read", "principal"),
  grantRow("developer", "create", "admission"),
];

const ADA = userRow({
  id: "v1:identity:user:ada",
  displayName: "Ada",
  primaryEmail: "ada@example.com",
  role: "user",
});

function seed(extra: Parameters<typeof fakeConnection>[0] = {}) {
  return fakeConnection({
    searchUsers: [ADA],
    byId: { "v1:identity:user:ada": ADA },
    activeRoles: LADDER,
    activeCapabilities: GRANTS,
    clientAccountsAll: [accountRow({ id: "acct-acme", name: "Acme", domain: "acme.com" })],
    groupsAll: [groupRow({ id: "g-acme", name: "Acme", kind: "account", accountId: "acct-acme" })],
    ...extra,
  });
}

async function openAda(connection: Conn, role = "owner", showDeactivated = false, capabilities?: EffectiveCapability[]) {
  if (capabilities) setEffectiveCapabilities(capabilities);
  else installSeededAccess(role);
  h.connection = connection;
  const view = renderApp(
    withSession(
      <UsersApp
        sectionId="people"
        navigate={() => {}}
        askContext={() => {}}
        store={memoryStore({ showDeactivated })}
      />,
      { role },
    ),
  );
  await click(await screen.findByRole("button", { name: /Ada/ }));
  await screen.findByText("Role");
  return view;
}

/** The rungs the ladder is offering, by their accessible state. */
function offeredRungs(): string[] {
  const ladder = openSelect(screen.getByRole("combobox", { name: /The cluster's roles/ }));
  return within(ladder)
    .getAllByRole("option")
    .filter((node) => node.getAttribute("aria-disabled") !== "true")
    .map((node) => node.textContent ?? "");
}

// ===========================================================================
// THE OFFERED-RUNG RULE, MIRRORED FROM auth.MayAssignRole
// ===========================================================================
// The server is the authority and refuses the same write whatever this
// renders. What these cases pin is that the ladder OFFERS what the server
// would accept: a ladder offering every rung teaches an operator they may hand
// out any of them, and they find out otherwise by being refused.

describe("the offered rungs", () => {
  it("offers an owner lower roles and keeps ownership transfer separate", async () => {
    await openAda(seed());
    const offered = offeredRungs().join(" ");
    // The owner carve-out: two owners share a rank, so a strict comparison
    // cannot express owner -> owner, and a cluster could never name a second
    // owner or hand itself on.
    expect(offered).not.toContain("Owner");
    expect(offered).toContain("Admin");
    expect(offered).toContain("Viewer");
  });

  it("offers an admin nothing at or above their own rung", async () => {
    await openAda(seed(), "admin");
    const offered = offeredRungs().join(" ");
    expect(offered).toContain("Viewer");
    // developer is 300, admin 200 -- the ladder's own ordering, which the
    // shell reads from the cluster rather than carrying its own copy of.
    expect(offered).not.toContain("Developer");
    expect(offered).not.toContain("Owner");
    expect(screen.getByText(/Only rungs below your own are offered/)).toBeTruthy();
  });

  it("offers a developer no rung at all, and says why", async () => {
    // Developer ranks ABOVE admin and holds strictly fewer principal verbs:
    // read-on-principal and create-on-admission, and no update. Rank alone
    // would offer them four rungs the server refuses one by one.
    await openAda(seed(), "developer");
    expect(offeredRungs()).toEqual([]);
    expect(screen.getAllByText(/does not carry changing what somebody is/).length).toBeGreaterThan(0);
  });

  it("does not offer a scoped role to somebody outside that client's group", async () => {
    // The rung is DRAWN and dashed rather than dropped: a ladder that showed a
    // different number of rungs on two people's pages would leave the reader
    // with nothing to explain the difference.
    const view = await openAda(seed());
    const ladder = openSelect(screen.getByRole("combobox", { name: /The cluster's roles/ }));
    expect(within(ladder).getByText("Acme lead")).toBeTruthy();
    expect(offeredRungs().join(" ")).not.toContain("Acme lead");
    view.unmount();
  });

  it("offers a scoped role once the person is in that client's group", async () => {
    const view = await openAda(
      seed({
        groupsForUser: {
          "v1:identity:user:ada": [
            membershipRow({ id: "m1", groupId: "g-acme", userId: "v1:identity:user:ada" }),
          ],
        },
      }),
    );
    await waitFor(() => expect(offeredRungs().join(" ")).toContain("Acme lead"));
    view.unmount();
  });
});

// ===========================================================================
// THE WRITES
// ===========================================================================

describe("opening a person", () => {
  it("does not ask for sessions or offer management without the required capabilities", async () => {
    const connection = seed();
    // A custom role's set: it reads the list and manages nobody. The developer
    // role did until 2026-11-25, when it was given the principal and group verbs.
    const readOnly = seededAccessFor("developer").filter(
      (c) => c.verb === "read" || (c.resource !== "principal" && c.resource !== "group"),
    );
    await openAda(connection, "developer", false, readOnly);
    expect(connection.query.sessionsForSubjectAdmin).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "Deactivate" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add to a group" })).toBeNull();
    expect(screen.getByText("Signs in with")).toBeTruthy();
    // No "Joined": the client only sees the newest version's time, which is the
    // last change to the person, not when they joined.
    expect(screen.queryByText("Joined")).toBeNull();
  });

  it.each(["admin", "developer", "owner"])("%s can read sessions and manage lower-ranked people", async role => {
    const connection = seed();
    await openAda(connection, role);
    await waitFor(() => expect(connection.query.sessionsForSubjectAdmin).toHaveBeenCalled());
    expect(screen.getByRole("button", { name: "Deactivate" })).toBeTruthy();
  });

  it("re-reads them through the authorized path rather than trusting the list", async () => {
    // `v1:identity:user` broadcasts CREATES ONLY -- the row churns on
    // `lastSeenAt`, so an update rule would be an event per person per
    // heartbeat across the mesh forever. The list's copy is therefore only as
    // fresh as the seed, which makes a page opened deliberately about one row
    // exactly the right place to pay for one authorized read.
    const connection = seed();
    const view = await openAda(connection);
    const rereads = connection.query.executeNamed.mock.calls.filter((c: unknown[]) =>
      String(c[1] ?? "").includes("v1:identity:user:ada"),
    );
    expect(rereads.length).toBeGreaterThan(0);
    view.unmount();
  });
});

describe("changing a role", () => {
  it("shows the accepted value, and only after the server accepted it", async () => {
    const connection = seed();
    connection.dispatcher.sendAndWait.mockResolvedValue(adminOk());
    await openAda(connection);

    const ladder = openSelect(screen.getByRole("combobox", { name: /The cluster's roles/ }));
    await click(within(ladder).getByRole("option", { name: /^Admin/ }));

    await waitFor(() =>
      expect(connection.dispatcher.sendAndWait).toHaveBeenCalledWith(
        expect.objectContaining({
          identityAdmin: expect.objectContaining({
            setUserRole: { userId: "v1:identity:user:ada", role: "admin" },
          }),
        }),
        undefined,
      ),
    );
    await waitFor(() => {
      expect(screen.getByRole("combobox", { name: /The cluster's roles/ }).textContent).toContain("Admin");
    });
  });

  it("leaves the old rung marked when the write is refused, and says why in the server's words", async () => {
    const connection = seed();
    connection.dispatcher.sendAndWait.mockResolvedValue(
      adminRefusal("an inviter cannot grant above their own role"),
    );
    await openAda(connection);

    const ladder = openSelect(screen.getByRole("combobox", { name: /The cluster's roles/ }));
    await click(within(ladder).getByRole("option", { name: /^Admin/ }));

    expect(await screen.findByText(/an inviter cannot grant above their own role/)).toBeTruthy();
    expect(screen.getByRole("combobox", { name: /The cluster's roles/ }).textContent).toContain("Member");
  });
});

// ===========================================================================
// THE ACTS, AND THE STATE THEY FOLLOW (rule 12)
// ===========================================================================

describe("the action bar", () => {
  it("offers Deactivate on an active person", async () => {
    const view = await openAda(seed());
    const bar = screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar).getByText("Active")).toBeTruthy();
    expect(within(bar).getByRole("button", { name: "Deactivate" })).toBeTruthy();
    expect(within(bar).queryByRole("button", { name: "Reactivate" })).toBeNull();
    view.unmount();
  });

  it("offers Reactivate, and nothing else, on a deactivated one", async () => {
    const retired = userRow({ id: "v1:identity:user:ada", displayName: "Ada", active: false });
    // The roster hides deactivated people unless the setting says otherwise
    // (rule 4), so this one is opened with the preference on -- which is the
    // only way somebody reaches a retired account's page at all.
    const view = await openAda(
      seed({ searchUsers: [retired], byId: { "v1:identity:user:ada": retired } }),
      "owner",
      true,
    );
    const bar = screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar).getByText("Deactivated")).toBeTruthy();
    expect(within(bar).getByRole("button", { name: "Reactivate" })).toBeTruthy();
    expect(within(bar).queryByRole("button", { name: "Deactivate" })).toBeNull();
    view.unmount();
  });

  it("does not offer Reset sign-in policy to somebody who already has links", async () => {
    // AN ILLEGAL ACT IS ABSENT, NEVER DISABLED. Re-enabling links for somebody
    // who already has them is a write with no meaning.
    const view = await openAda(seed());
    const bar = screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar).queryByRole("button", { name: "Reset sign-in policy" })).toBeNull();
    view.unmount();
  });

  it("offers it to somebody actually on passkey_only", async () => {
    const locked = userRow({
      id: "v1:identity:user:ada",
      displayName: "Ada",
      signInPolicy: "passkey_only",
    });
    const view = await openAda(
      seed({ searchUsers: [locked], byId: { "v1:identity:user:ada": locked } }),
    );
    const bar = screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar).getByRole("button", { name: "Reset sign-in policy" })).toBeTruthy();
    view.unmount();
  });

  it("gives a peer the state and no acts, and says the row is read-only", async () => {
    // BRAND-NEW STATE under rank-visible reads: a row you cannot edit used to
    // be a row you could not SEE, so an editor that simply refused to save
    // would read as a bug.
    const peer = userRow({ id: "v1:identity:user:ada", displayName: "Ada", role: "owner" });
    await openAda(seed({ searchUsers: [peer], byId: { "v1:identity:user:ada": peer } }), "admin");
    const bar = screen.getByRole("group", { name: "What you can do with this" });
    expect(within(bar).queryByRole("button", { name: "Deactivate" })).toBeNull();
    expect(screen.getByText(/Read-only/)).toBeTruthy();
  });
});

// ===========================================================================
// THE GROUPS PANEL
// ===========================================================================

describe("the groups panel", () => {
  it("reads this person's memberships and names why each one is there", async () => {
    const connection = seed({
      groupsForUser: {
        "v1:identity:user:ada": [
          membershipRow({
            id: "m1",
            groupId: "g-acme",
            userId: "v1:identity:user:ada",
            origin: "domain",
          }),
        ],
      },
    });
    await openAda(connection);

    expect(await screen.findByText("joined on @acme.com")).toBeTruthy();
    expect(connection.query.groupsForUser.mock.calls[0]?.[0]).toMatchObject({
      userId: "v1:identity:user:ada",
    });
  });

  it("marks only the group being removed as Removing...", async () => {
    // The busy state was keyed on the person, so removing Ada from one group
    // (or any other write about her) drew "Removing..." on every group row.
    const connection = seed({
      groupsAll: [
        groupRow({ id: "g-acme", name: "Acme", kind: "account", accountId: "acct-acme" }),
        groupRow({ id: "g-beta", name: "Beta" }),
      ],
      groupsForUser: {
        "v1:identity:user:ada": [
          membershipRow({ id: "m1", groupId: "g-acme", userId: "v1:identity:user:ada" }),
          membershipRow({ id: "m2", groupId: "g-beta", userId: "v1:identity:user:ada" }),
        ],
      },
    });
    connection.query.groupMemberRemove.mockImplementation(() => new Promise(() => {}));
    await openAda(connection);
    await click(await screen.findByRole("button", { name: "Remove from Acme" }));
    expect(screen.getByRole("button", { name: "Remove from Acme" }).textContent).toBe("Removing...");
    expect(screen.getByRole("button", { name: "Remove from Beta" }).textContent).toBe("Remove");
  });

  it("lists a primary person's groups and says where their role places them", async () => {
    // Nobody stands in every account's group any more (client approval, step
    // 1): a primary developer is in the primary account by their role, and in
    // a client account only where its People lists them, so their membership
    // rows are listed as anybody's are.
    const staff = userRow({ id: "v1:identity:user:ada", displayName: "Ada", role: "developer" });
    await openAda(seed({
      searchUsers: [staff],
      byId: { "v1:identity:user:ada": staff },
      groupsAll: [groupRow({ id: "g-acme", name: "Acme", kind: "account", accountId: "acct-acme" })],
      groupsForUser: { "v1:identity:user:ada": [membershipRow({ id: "m1", groupId: "g-acme", userId: "v1:identity:user:ada" })] },
    }));
    expect(await screen.findByText("In the primary account by their role. A client account counts them only where its People lists them.")).toBeTruthy();
    expect(await screen.findByRole("list", { name: "The groups Ada is in" })).toBeTruthy();
    expect(screen.queryByText(/standing/)).toBeNull();
  });

  it("says nothing about the primary account for a person below admin", async () => {
    const member = userRow({ id: "v1:identity:user:ada", displayName: "Ada", role: "user" });
    await openAda(seed({ searchUsers: [member], byId: { "v1:identity:user:ada": member } }));
    await screen.findByRole("region", { name: "Groups for Ada" });
    expect(screen.queryByText(/In the primary account by their role/)).toBeNull();
  });
});
