import { StrictMode } from "react";
import { render, screen, fireEvent } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import {
  finishSandboxRequest,
  readSandboxRequest,
  sandboxReturnUrl,
} from "../../src/auth/sandboxRequest";
import { SandboxEntry } from "../../src/auth/SandboxEntry";
import { SignIn } from "../../src/chrome/SignIn";

const auth = vi.hoisted(() => ({ authorize: vi.fn() }));
vi.mock("../../src/live/connection", () => {
  const connection = { query: { siteSandboxAuthorizeBrowser: auth.authorize } };
  return { useOsConnection: () => connection };
});
vi.mock("../../src/auth/identityClient", () => ({
  canCoordinateIdentityRefresh: () => true,
}));

const request = {
  siteId: "site-1",
  hostname: "sandbox.example.test",
  challenge: "a".repeat(64),
};
const path =
  "/?sandboxSite=site-1&sandboxHost=sandbox.example.test&sandboxChallenge=" +
  request.challenge;
const ticket = "mql_prv_" + "A".repeat(43);
const entry = "https://sandbox.example.test/_memql/preview?grant=" + ticket;

beforeEach(() => {
  history.replaceState({}, "", "/");
  sessionStorage.clear();
  localStorage.clear();
  auth.authorize.mockReset();
});

it("restores the sandbox after sign-in and clears the completed request", () => {
  history.replaceState({}, "", path);
  expect(readSandboxRequest(window)).toEqual(request);
  expect(location.search).toBe("");
  sessionStorage.clear();
  expect(readSandboxRequest(window)).toBeNull();
  history.replaceState({}, "", "/auth/callback");
  expect(readSandboxRequest(window)).toEqual(request);
  finishSandboxRequest(window, request);
  expect(readSandboxRequest(window)).toBeNull();
});

it("requires a valid browser challenge and the matching sandbox callback", () => {
  history.replaceState({}, "", path.replace(request.challenge, "short"));
  expect(readSandboxRequest(window)).toBeNull();
  expect(sandboxReturnUrl(request, entry)).toBe(entry);
  for (const value of [
    entry.replace("sandbox.", "live."),
    entry.replace("https:", "http:"),
    entry.replace("/_memql/preview", "/"),
    entry + "#extra",
    entry + "&other=1",
  ]) {
    expect(() => sandboxReturnUrl(request, value)).toThrow();
  }
});

it("shows who may sign in before starting the sign-in flow", () => {
  const signIn = vi.fn().mockResolvedValue(undefined);
  render(<SignIn sandbox status="signed-out" onSignIn={signIn} />);
  expect(
    screen.getByRole("heading", { name: "Sandbox access denied" }),
  ).toBeTruthy();
  expect(signIn).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  expect(signIn).toHaveBeenCalledOnce();
});

it("shows denied access for an authenticated outsider", async () => {
  auth.authorize.mockRejectedValue(
    new Error("You are not authorized to view this sandbox."),
  );
  render(
    <StrictMode>
      <SandboxEntry request={request} />
    </StrictMode>,
  );
  expect(
    await screen.findByRole("heading", { name: "Sandbox access denied" }),
  ).toBeTruthy();
  expect(auth.authorize).toHaveBeenCalledOnce();
  expect(screen.getByText(/Only owners and developers/)).toBeTruthy();
});
