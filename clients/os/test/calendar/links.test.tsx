import { StrictMode } from "react";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { AuthSourceProvider } from "../../src/auth/context";
import { CallkeyLinks } from "../../src/apps/calendar/CallkeyLinks";
import { captureCalendarOpen, takeCalendarSettings } from "../../src/apps/calendar/openCalendar";
import { withSession } from "../email/harness";

const proof = vi.hoisted(() => ({ get: vi.fn(), close: vi.fn() }));
vi.mock("../../src/auth/passkeys", async importOriginal => ({
  ...(await importOriginal<typeof import("../../src/auth/passkeys")>()), assertionPrompt: () => proof,
}));
afterEach(() => {
  vi.unstubAllGlobals();
  window.history.replaceState({}, "", "/");
});
const auth = { bearer: async () => "fixture-user-token", refresh: async () => null };

it("scrubs the request and returns only its scoped grant to the server-approved Callkey origin", async () => {
  const id = "r".repeat(43);
  window.history.replaceState({}, "", `/?calendar=settings&keep=yes#callkeyRequest=${id}`);
  captureCalendarOpen(window);
  expect(window.location.search).toBe("?keep=yes");
  expect(window.location.hash).toBe("");
  expect(takeCalendarSettings()).toBe(true);
  const post = vi.fn();
  vi.stubGlobal("opener", { closed: false, postMessage: post });
  const send = vi.fn(async (path: string, init: RequestInit) => {
    expect(init.credentials).toBe("same-origin");
    expect(path.startsWith("/auth/webauthn/callkey/")).toBe(true);
    if (path.endsWith("/begin")) {
      expect(JSON.parse(String(init.body))).toEqual({ requestId: id });
      return Response.json({ challengeId: "approval", origin:"https://calls.example", action:"link", accountId:"key-1", keyLabel:"Fixture key", requestOptions:{publicKey:{rpId:"identity.example"}} });
    }
    if (path.endsWith("/finish")) return Response.json({ grant:"one-use", origin:"https://calls.example" });
    return Response.json({links:[]});
  });
  vi.stubGlobal("fetch", send);
  proof.get.mockResolvedValue({id:"OS-proof"});
  render(<StrictMode>{withSession(<AuthSourceProvider source={auth}><CallkeyLinks /></AuthSourceProvider>)}</StrictMode>);
  const consent = await screen.findByRole("button",{ name:"Approve with MemQL passkey" });
  expect(send.mock.calls.filter(([path]) => path.endsWith("/begin"))).toHaveLength(1);
  expect(screen.getByText(/Link Fixture key.*calls.example/)).toBeTruthy();
  expect(proof.get).not.toHaveBeenCalled();
  fireEvent.click(consent);
  await waitFor(() => expect(post).toHaveBeenCalledWith({ type:"memql-callkey:approval", requestId:id, grant:"one-use" },"https://calls.example"));
  expect(proof.get).toHaveBeenCalledWith({rpId:"identity.example"});
  expect(JSON.stringify(post.mock.calls)).not.toContain("fixture-user-token");
});
