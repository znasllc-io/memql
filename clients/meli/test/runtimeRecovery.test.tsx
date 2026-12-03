import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { RuntimeProvider, useRuntime } from "../src/runtime/Runtime";
import type { CanvasView } from "../src/Canvas";

const dial = vi.hoisted(() => vi.fn());
vi.mock("@znasllc-io/memql-sdk-core/transport", async original => ({
  ...await original<object>(), Connection: {dial},
}));
vi.mock("../src/Canvas", () => ({
  Canvas: ({view}: {view: CanvasView}) => <main>{view.heading}{view.actions?.map(a => <button key={a.label}>{a.label}</button>)}</main>,
}));
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); localStorage.clear(); });

function Probe() {
  const runtime = useRuntime();
  return <div data-testid="workspace">
    {runtime.access.userId}
    {runtime.accessIssue && <span>{runtime.accessIssue.message} {runtime.accessIssue.errorId}</span>}
  </div>;
}

it("revalidates a healthy workspace on return, preserves it during a catalog outage, and closes it on revoked standing", async () => {
  const socket = {
    status: "connected", close: vi.fn(), retryNow: vi.fn(),
    query: { getMyAccess: vi.fn(async () => ({userId: "alice", role: "owner", accountIds: []})) },
  };
  dial.mockReset().mockResolvedValue(socket);
  const locks = { request: vi.fn((_key, _options, fn) => fn()) };
  Object.defineProperty(navigator, "locks", {configurable: true, value: locks});
  let status = 200, tokens = 0, catalogs = 0;
  vi.stubGlobal("fetch", vi.fn(async (input: string) => {
    const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), {status});
    if (input === "/runtime-config.json") return json({identityUrl: "https://identity.test", oauthClientId: "memql-meli"});
    if (input === "/auth/refresh") {
      tokens++;
      return json({access_token:"valid-bearer", expires_in:3600});
    }
    if (input === "/meli/apps") {
      catalogs++;
      return json(status === 200
        ? {userId: "alice", apps: [], readable: [], accessKey: "team-a"}
        : {error_id: "ERR-cab123"}, status);
    }
    throw Error("Unexpected request " + input);
  }));
  const wake = async (name: string) => {
    await act(async () => {window.dispatchEvent(new Event(name));});
  };
  render(<RuntimeProvider><Probe /></RuntimeProvider>);
  const workspace = await screen.findByTestId("workspace");
  const initialReads = catalogs;
  await wake("focus");
  expect(catalogs).toBe(initialReads + 1);
  expect(tokens).toBe(1);
  expect(socket.query.getMyAccess.mock.calls.length).toBeGreaterThan(1);
  status = 503;
  await wake("focus");
  expect(screen.getByTestId("workspace")).toBe(workspace);
  expect(workspace.textContent).toContain("Meli couldn’t refresh workspace access. ERR-cab123");
  expect(workspace.textContent).not.toContain("connection was interrupted");
  expect(socket.close).not.toHaveBeenCalled();
  status = 200;
  await wake("online");
  expect(workspace.textContent).toBe("alice");
  expect(socket.retryNow).not.toHaveBeenCalled();
  socket.status = "reconnecting";
  await wake("pageshow");
  expect(socket.retryNow).toHaveBeenCalledTimes(1);
  socket.status = "connected";
  status = 403;
  await wake("focus");
  await waitFor(() => expect(screen.queryByTestId("workspace")).toBeNull());
  expect(screen.getByRole("button", {name: "Sign in"})).toBeTruthy();
  expect(socket.close).toHaveBeenCalledTimes(1);
  expect(dial).toHaveBeenCalledTimes(1);
  expect(tokens).toBe(1);
});
