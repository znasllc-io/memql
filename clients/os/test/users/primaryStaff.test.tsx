import { screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { UsersApp } = await import("../../src/apps/users/UsersApp");
const { accountRow, fakeConnection, groupRow, membershipRow, roleRow, userRow, withSession } = await import("./harness");
const { click, memoryStore, renderApp } = await import("./mount");

// PRIMARY STAFF KEEP THE CLUSTER'S DIRECTORY (client approval design, step 1).
//
// Since the client boundary a primary person's MyAccess reply is not every
// account: it says primaryStaff, beside the accounts they reach. Users read
// "every account" as "is cluster staff", so a primary person lost the cluster's
// people roster and, when their role was one the cluster authored, was sent to
// a client's people page. The shell asks `isClusterStaff` now, which is
// primaryStaff or every account.

const LADDER = [
  roleRow({ slug: "viewer", name: "Viewer", rank: 50, aliases: ["reader"] }),
  roleRow({ slug: "user", name: "Member", rank: 100, aliases: ["writer"] }),
  roleRow({ slug: "admin", name: "Admin", rank: 200 }),
  roleRow({ slug: "support-lead", name: "Support lead", rank: 250, predefined: false }),
  roleRow({ slug: "developer", name: "Developer", rank: 300 }),
  roleRow({ slug: "owner", name: "Owner", rank: 400 }),
];

function seed() {
  return fakeConnection({
    activeRoles: LADDER,
    clientAccountsAll: [accountRow({ id: "acct-acme", name: "Acme" })],
    searchUsers: [userRow({ id: "u1", displayName: "Ada", role: "admin" })],
  });
}

function mount(session: Parameters<typeof withSession>[1]) {
  const connection = seed();
  h.connection = connection;
  const view = renderApp(
    withSession(<UsersApp sectionId="roles" navigate={() => {}} askContext={() => {}} store={memoryStore()} />, session),
  );
  return { connection, view };
}

describe("a primary person whose reply is not every account", () => {
  it("reads the cluster's people for the roles they hold", async () => {
    const { connection, view } = mount({ role: "developer", primaryStaff: true, everyAccount: false });
    const list = await screen.findByRole("list", { name: /This cluster's roles/ });
    const admin = within(list).getAllByRole("button").find((row) => (row.textContent ?? "").includes("Admin"));
    expect(admin?.textContent).toContain("1 person");
    expect(connection.query.searchUsers).toHaveBeenCalled();
    view.unmount();
  });

  it("holding a role the cluster authored, gets the directory and not a client's people page", async () => {
    const { view } = mount({ role: "support-lead", primaryStaff: true, everyAccount: false });
    expect(await screen.findByRole("list", { name: /This cluster's roles/ })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "People and groups" })).toBeNull();
    view.unmount();
  });

  it("names a group's members from the cluster's people, and opens each one", async () => {
    // A group tied to no account: its page reads the cluster's roster for
    // cluster staff, and the organization-scoped roster for anybody else.
    const connection = fakeConnection({
      activeRoles: LADDER,
      groupsAll: [groupRow({ id: "g-reviewers", name: "Reviewers" })],
      membersOfGroup: { "g-reviewers": [membershipRow({ id: "m-ada", groupId: "g-reviewers", userId: "u1" })] },
      searchUsers: [userRow({ id: "u1", displayName: "Ada", role: "admin" })],
    });
    h.connection = connection;
    const view = renderApp(
      withSession(<UsersApp sectionId="groups" navigate={() => {}} askContext={() => {}} store={memoryStore()} />, { role: "developer", primaryStaff: true, everyAccount: false }),
    );
    await click(await screen.findByRole("button", { name: /Reviewers/ }));
    const members = await screen.findByRole("list", { name: "The people in Reviewers" });
    // The row opens the person: only cluster staff are given that, and only
    // the cluster roster names Ada.
    expect(await within(members).findByRole("button", { name: /^Ada/ })).toBeTruthy();
    expect(connection.query.groupPeople).not.toHaveBeenCalled();
    view.unmount();
  });

  it("is told apart from a client's own person, who manages the people of their accounts", async () => {
    // The control: the same role, with neither flag, is a client's person.
    const { connection, view } = mount({ role: "support-lead", primaryStaff: false, everyAccount: false });
    expect(await screen.findByRole("heading", { name: "People and groups" })).toBeTruthy();
    expect(screen.queryByRole("list", { name: /This cluster's roles/ })).toBeNull();
    expect(connection.query.searchUsers).not.toHaveBeenCalled();
    view.unmount();
  });
});
