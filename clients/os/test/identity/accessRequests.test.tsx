import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Connection } from "@znasllc-io/memql-sdk-core/client";

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

const { SessionProvider } = await import("../../src/chrome/access");
const { IdentityApp } = await import("../../src/apps/identity/IdentityApp");
const { UNKNOWN_RUNTIME_CONFIG } = await import("../../src/cluster/config");
const { disposeSessionCollections } = await import("../../src/live/sessionCollections");

// IDENTITY'S ACCESS REQUESTS ARE CLUSTER STAFF'S (client approval design, step
// 1). Since the client boundary a primary person's MyAccess reply is not every
// account: it says primaryStaff, beside the accounts they reach. Identity
// read "every account" as "is cluster staff" and told a primary admin that
// access requests are reviewed by cluster administrators, which they are.

const OPEN = { id: "request-1", name: "Ada", email: "ada@team.test", status: "pending", additionalContext: "Help with our project" };

function rows(values: Record<string, unknown>[]) {
  return { rows: () => values, meta: () => ({ cursor: "" }) };
}

function mount(access: { role: string; primaryStaff?: boolean; everyAccount?: boolean }) {
  const connection = {
    dispatcher: {},
    subscriptions: null,
    query: {
      pendingAccessRequests: vi.fn(async () => rows([OPEN])),
      activeRoles: vi.fn(async () => rows([])),
      activeCapabilities: vi.fn(async () => rows([])),
    },
  };
  h.connection = connection;
  render(
    <SessionProvider value={{ access: { userId: "u-1", primaryEmail: "me@example.test", roleName: "", rank: 0, ...access }, config: { ...UNKNOWN_RUNTIME_CONFIG, domain: "example.test" } }}>
      <IdentityApp sectionId="requests" navigate={vi.fn()} askContext={vi.fn()} />
    </SessionProvider>,
  );
  return connection;
}

afterEach(() => {
  cleanup();
  if (h.connection) disposeSessionCollections(h.connection as Connection);
  h.connection = null;
});

const NOT_YOURS = "Access requests are reviewed by cluster administrators.";

describe("Identity's access requests", () => {
  it("are read by a primary admin whose reply is not every account", async () => {
    const connection = mount({ role: "admin", primaryStaff: true, everyAccount: false });
    expect(await screen.findByRole("button", { name: /Ada/ })).toBeTruthy();
    expect(connection.query.pendingAccessRequests).toHaveBeenCalled();
    expect(screen.queryByText(NOT_YOURS)).toBeNull();
  });

  it("are read by the cluster acting for itself", async () => {
    mount({ role: "owner", everyAccount: true });
    expect(await screen.findByRole("button", { name: /Ada/ })).toBeTruthy();
  });

  it("are not read for a client's own person", () => {
    const connection = mount({ role: "user", primaryStaff: false, everyAccount: false });
    expect(screen.getByText(NOT_YOURS)).toBeTruthy();
    expect(connection.query.pendingAccessRequests).not.toHaveBeenCalled();
  });
});
