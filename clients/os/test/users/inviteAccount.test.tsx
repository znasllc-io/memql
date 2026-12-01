import { act, render, renderHook, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

// An invitation can name the account its recipient joins and the role it gives
// them there, Owner included (client approval, Task C3). The Users actions are
// what the People tab's owner change (Task C5) and the invite page (Task E1)
// call, so the account must reach the wire through both the issue and the
// re-send, and a call that names none must send what it sent before.

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { useUsersActions } = await import("../../src/apps/users/actions");
const { InvitePage } = await import("../../src/apps/users/InvitePage");
const { invitationFromRow } = await import("../../src/apps/users/rows");
const { accountFromRow } = await import("../../src/apps/accounts/rows");
const { accountRow, adminRefusal, fakeConnection, invitationRow, withSession } = await import("./harness");
const { click } = await import("./mount");
const { readTheBar } = await import("../readTheBar");

function connected() {
  const connection = fakeConnection();
  connection.dispatcher.sendAndWait.mockResolvedValue({
    identityAdminResult: { ok: true, errorCode: 0, auditEventId: "v1:identity:auditEvent:a1", invitationUrl: "https://identity.example.com/invitation?code=x" },
  });
  h.connection = connection;
  return connection;
}

function sentInvitation(connection: ReturnType<typeof fakeConnection>, call: number): Record<string, unknown> {
  const message = connection.dispatcher.sendAndWait.mock.calls[call]?.[0] as { identityAdmin?: { issueUserInvitation?: Record<string, unknown> } } | undefined;
  const invitation = message?.identityAdmin?.issueUserInvitation;
  if (!invitation) throw new Error(`call ${call} sent no invitation`);
  return invitation;
}

describe("an invitation that names an account", () => {
  it("puts the account and its role on the wire, and nothing new when none is named", async () => {
    const connection = connected();
    const { result } = renderHook(() => useUsersActions());

    await act(async () => {
      await result.current.issueInvitation("kit@acme.com", "viewer", ["acct-acme"], { accountId: "acme", accountRole: "owner" });
    });
    expect(sentInvitation(connection, 0)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"], accountId: "acme", accountRole: "owner" });

    await act(async () => {
      await result.current.issueInvitation("kit@acme.com", "user");
    });
    expect(sentInvitation(connection, 1)).toEqual({ email: "kit@acme.com", role: "user", ttlSeconds: 0 });
  });

  it("re-sends with the account it is given, then withdraws the stale invitation", async () => {
    const connection = connected();
    const { result } = renderHook(() => useUsersActions());

    await act(async () => {
      await result.current.resendInvitation("inv-1", "kit@acme.com", "viewer", ["acct-acme"], { accountId: "acme", accountRole: "admin" });
    });
    expect(sentInvitation(connection, 0)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"], accountId: "acme", accountRole: "admin" });
    expect(connection.dispatcher.sendAndWait.mock.calls[1]?.[0]).toMatchObject({ identityAdmin: { revokeUserInvitation: { invitationId: "inv-1" } } });

    await act(async () => {
      await result.current.resendInvitation("inv-2", "kit@acme.com", "viewer", ["acct-acme"]);
    });
    expect(sentInvitation(connection, 2)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"] });
  });

  // AN OWNER INVITATION IS ONE AT A TIME PER ACCOUNT (Task C3's
  // account_owner_invitation_pending), so its re-send withdraws the stale one
  // FIRST: issued first, the fresh one would be refused while the stale one
  // stands.
  it("re-sends an owner invitation by withdrawing the stale one first", async () => {
    const connection = connected();
    const { result } = renderHook(() => useUsersActions());

    await act(async () => {
      await result.current.resendInvitation("inv-owner", "kit@acme.com", "viewer", ["acct-acme"], { accountId: "acme", accountRole: "owner" });
    });

    expect(connection.dispatcher.sendAndWait.mock.calls[0]?.[0]).toMatchObject({ identityAdmin: { revokeUserInvitation: { invitationId: "inv-owner" } } });
    expect(sentInvitation(connection, 1)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"], accountId: "acme", accountRole: "owner" });
  });

  it("sends no fresh owner invitation when the stale one could not be withdrawn", async () => {
    const connection = connected();
    connection.dispatcher.sendAndWait.mockResolvedValueOnce(adminRefusal("identity admin: only the cluster's owner can withdraw an owner invitation"));
    const { result } = renderHook(() => useUsersActions());

    await act(async () => {
      expect(await result.current.resendInvitation("inv-owner", "kit@acme.com", "viewer", ["acct-acme"], { accountId: "acme", accountRole: "owner" })).toBeNull();
    });

    expect(connection.dispatcher.sendAndWait).toHaveBeenCalledTimes(1);
    expect(result.current.refusal?.detail).toContain("only the cluster's owner can withdraw an owner invitation");
  });
});

// THE INVITED PERSON'S PAGE RE-SENDS WHAT THE INVITATION SAYS (Task E1): the
// account and the role in it come from the row, so the fresh invitation places
// the person where the stale one would have.
describe("re-sending from the invited person's page", () => {
  function InvitedPage({ row }: { row: Record<string, unknown> }) {
    const actions = useUsersActions();
    const invitation = invitationFromRow({ ...invitationRow({ id: "inv-1" }), ...row });
    return (
      <InvitePage
        invitationId="inv-1"
        invitation={invitation}
        groups={[]}
        accounts={[accountFromRow(accountRow({ id: "acme", name: "Acme" }))]}
        catalog={{ roles: [], grants: [], state: "ready", error: "", reload: () => {} }}
        actions={actions}
        viewerRole="owner"
        onBack={() => {}}
        onIssued={() => {}}
      />
    );
  }

  it("names the invitation's account and role, and says them", async () => {
    const connection = connected();
    render(withSession(<InvitedPage row={{ inviteeEmail: "kit@acme.com", inviteeRole: "viewer", groupIds: ["acct-acme"], accountId: "acme", accountRole: "admin" }} />));

    expect(screen.getByText("Acme")).toBeTruthy();
    expect(screen.getByText("Admin")).toBeTruthy();
    await readTheBar();
    await click(screen.getByRole("button", { name: "Resend" }));

    await waitFor(() =>
      expect(sentInvitation(connection, 0)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"], accountId: "acme", accountRole: "admin" }),
    );
  });

  it("names none for an invitation issued before invitations named one", async () => {
    const connection = connected();
    render(withSession(<InvitedPage row={{ inviteeEmail: "kit@acme.com", inviteeRole: "viewer", groupIds: ["acct-acme"] }} />));

    await readTheBar();
    await click(screen.getByRole("button", { name: "Resend" }));

    // The server reads the account from the account's own group it carries.
    await waitFor(() =>
      expect(sentInvitation(connection, 0)).toEqual({ email: "kit@acme.com", role: "viewer", ttlSeconds: 0, groupIds: ["acct-acme"] }),
    );
  });
});
