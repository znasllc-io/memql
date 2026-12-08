import { describe, expect, it } from "vitest";
import { defaultOrganization, organizationChosen } from "../../src/apps/accounts/organization";
import { accountFromRow } from "../../src/apps/accounts/rows";
import { accessFromSummary } from "../../src/modules/profile/useResolvedAccess";
import type { ProfileAccess } from "../../src/modules/profile/access";

const accounts = ["self", "acme", "other"].map((id) => accountFromRow({ id, name: id, status: "active" }));
const access = (scope: Partial<ProfileAccess>): ProfileAccess => ({ userId: "me", primaryEmail: "me@example.test", role: "owner", roleName: "Owner", rank: 999, ...scope });

describe("organization defaults from verified access", () => {
  it("uses the session's account before staff and membership heuristics", () => {
    expect(defaultOrganization(accounts, access({ primaryStaff: true, accountIds: ["self", "acme"], sessionAccountId: "acme", sessionAccountSetBy: "chosen" }))).toBe("acme");
    expect(defaultOrganization(accounts, access({ accountIds: ["self", "acme"], sessionAccountId: "self", sessionAccountSetBy: "default" }))).toBe("self");
    expect(defaultOrganization(accounts.slice(1), access({ sessionAccountId: "self", sessionAccountSetBy: "chosen" }))).toBe("");
  });
  it("defaults operators to the cluster organization regardless of list order or other accounts", () => {
    expect(defaultOrganization([...accounts].reverse(), access({ everyAccount: true }))).toBe("self");
    expect(defaultOrganization(accounts, access({ everyAccount: true }))).toBe("self");
  });
  it("never substitutes a client when the cluster organization is missing or archived", () => {
    expect(defaultOrganization(accounts.slice(1), access({ everyAccount: true }))).toBe("");
    expect(defaultOrganization(accounts.slice(1, 2), access({ everyAccount: true }))).toBe("");
    expect(defaultOrganization([accountFromRow({ id: "self", status: "archived" }), ...accounts.slice(1)], access({ everyAccount: true }))).toBe("");
  });
  it("defaults primary staff to the cluster organization, whichever clients admitted them", () => {
    // Since the client boundary a primary person is not every account: MyAccess
    // names the accounts they reach. They still default to the cluster's own
    // organization, as the engine does for them (organizationDefaultAccount),
    // and never to a client because their list happens to hold one.
    expect(defaultOrganization(accounts, access({ primaryStaff: true, everyAccount: false, accountIds: ["self", "acme"] }))).toBe("self");
    expect(defaultOrganization([...accounts].reverse(), access({ primaryStaff: true, everyAccount: false, accountIds: ["acme", "self"] }))).toBe("self");
    expect(defaultOrganization(accounts.slice(1), access({ primaryStaff: true, everyAccount: false, accountIds: ["acme"] }))).toBe("");
  });
  it("defaults a client employee only to their sole authorized organization", () => {
    expect(defaultOrganization(accounts, access({ everyAccount: false, accountIds: ["acme"] }))).toBe("acme");
  });
  it("requires an explicit choice for multiple memberships, without rank or self fallback", () => {
    expect(defaultOrganization(accounts, access({ accountIds: ["self", "acme"] }))).toBe("");
    expect(defaultOrganization(accounts, access({ accountIds: [] }))).toBe("");
    expect(defaultOrganization(accounts, null)).toBe("");
  });
  it("does not offer an absent, archived or unverified organization as a default", () => {
    expect(defaultOrganization(accounts, access({ accountIds: ["foreign"] }))).toBe("");
    const archived = [accountFromRow({ id: "acme", status: "archived" })];
    expect(defaultOrganization(archived, access({ accountIds: ["acme"] }))).toBe("");
    expect(organizationChosen(archived, "acme")).toBe(false);
    expect(organizationChosen(accounts, "foreign")).toBe(false);
    expect(organizationChosen(accounts, "")).toBe(false);
  });
  it("preserves the server scope when projecting MyAccess into the OS session", () => {
    const projected = accessFromSummary({ ...access({}), accountIds: ["acme"], everyAccount: false } as Parameters<typeof accessFromSummary>[0]);
    expect(projected).toMatchObject({ accountIds: ["acme"], everyAccount: false, primaryStaff: false });
    const primary = accessFromSummary({ ...access({}), accountIds: ["self", "acme"], everyAccount: false, primaryStaff: true } as Parameters<typeof accessFromSummary>[0]);
    expect(primary).toMatchObject({ accountIds: ["self", "acme"], everyAccount: false, primaryStaff: true });
  });
});
