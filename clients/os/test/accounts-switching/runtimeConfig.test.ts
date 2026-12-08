import { describe, expect, it } from "vitest";

import { loadRuntimeConfig } from "../../src/cluster/config";

function reply(value: unknown): typeof fetch {
  return async () => ({ ok: true, json: async () => value }) as Response;
}

describe("the account front door in runtime config", () => {
  it("retains the edge-resolved account id and reserved name", async () => {
    const config = await loadRuntimeConfig(reply({
      identityUrl: "https://id.memql.acme.example",
      identityApiBaseUrl: "",
      oauthClientId: "os",
      authEnabled: true,
      domain: "example.test",
      account: { id: "acme", reservedName: "memql.acme.example" },
    }));
    expect(config.account).toEqual({ id: "acme", reservedName: "memql.acme.example" });
  });

  it("distinguishes an ordinary host and a malformed account from a front door", async () => {
    expect((await loadRuntimeConfig(reply({}))).account).toBeUndefined();
    expect((await loadRuntimeConfig(reply({ account: { id: "acme" } }))).account).toBeUndefined();
  });
});
