import type { AccountAccess } from "../src/apps/accounts/useAccountAccess";

export function accountAccessFixture(over: Partial<AccountAccess> = {}): AccountAccess {
  return {
    name: "Client", canBrowseClientDirectory: false,
    accountId: "a1", ownerUserId: "owner", primary: false, actorRole: "owner", clusterOwner: true, assignsApps: true,
    canManageMembers: true, canTransfer: true, canCreateClients: over.accountId === "self",
    transferCandidates: over.people?.filter(person => person.id !== (over.ownerUserId ?? "owner")) ?? [],
    initialOwnerCandidates: [{ id: "client-user", name: "Client person", email: "client@example.test" }],
    revision: "revision-one", apps: ["app:deployables"],
    people: [{ id: "owner", name: "Account owner", email: "owner@example.test", role: "owner", apps: ["app:deployables"] }],
    candidates: [], groups: [], invitations: [], ...over,
  };
}
