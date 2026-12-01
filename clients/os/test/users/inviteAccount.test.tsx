import { act, renderHook } from "@testing-library/react";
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
const { fakeConnection } = await import("./harness");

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
});
