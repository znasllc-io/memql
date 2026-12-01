import test from "node:test";
import assert from "node:assert/strict";
import { IdentityAdminClient } from "../src/identityadmin/identityAdmin.js";
import type { Dispatcher } from "../src/client/dispatcher.js";
import type { ClientMessage } from "../src/client/wire.js";

// An invitation can name the account its recipient joins and the role it gives
// them there, Owner included (client approval, Task C3). The two fields ride
// the request only when the caller names an account: every call that names
// none sends exactly what it sent before.

function recordingClient(): { client: IdentityAdminClient; sent: () => Record<string, unknown> } {
  let last: ClientMessage | undefined;
  const dispatcher = {
    sendAndWait: async (message: ClientMessage) => {
      last = message;
      return { identityAdminResult: { ok: true, invitationUrl: "https://identity.test/invitation?code=x", auditEventId: "audit-1" } };
    },
  } as unknown as Dispatcher;
  const sent = () => {
    const request = last && "identityAdmin" in last ? last.identityAdmin : null;
    assert.ok(request && "issueUserInvitation" in request, "no invitation was sent");
    return request.issueUserInvitation as unknown as Record<string, unknown>;
  };
  return { client: new IdentityAdminClient(dispatcher), sent };
}

test("an invitation names its account and the role in it when given one", async () => {
  const { client, sent } = recordingClient();
  await client.issueUserInvitation("kit@example.test", "viewer", 0, ["acct-acme"], {}, { accountId: "acme", accountRole: "owner" });
  assert.deepEqual(sent(), {
    email: "kit@example.test",
    role: "viewer",
    ttlSeconds: 0,
    groupIds: ["acct-acme"],
    accountId: "acme",
    accountRole: "owner",
  });
});

test("an invitation that names no account sends what it sent before", async () => {
  const { client, sent } = recordingClient();
  await client.issueUserInvitation("kit@example.test", "user", 0, ["g1"]);
  assert.deepEqual(sent(), { email: "kit@example.test", role: "user", ttlSeconds: 0, groupIds: ["g1"] });
  await client.issueUserInvitation("kit@example.test");
  assert.deepEqual(sent(), { email: "kit@example.test", role: "", ttlSeconds: 0 });
});
