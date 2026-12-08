import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ accounts: null as unknown }));
vi.mock("../../src/chrome/accounts/useMyAccounts", async (importOriginal) => ({
  ...(await importOriginal<object>()),
  useMyAccounts: () => h.accounts,
}));

import { Shell } from "../../src/chrome/Shell";
import { resetIdsForTest } from "../../src/system/desks";
import { setEffectiveCapabilities } from "../../src/system/roles";
import { LocalDesktopStore } from "../../src/system/store";
import { StubAskTransport } from "../ask/stubTransport";
import { installSeededAccess } from "../seededAccess";

const ACCESS = {
  userId: "u-1", primaryEmail: "ada@example.test", role: "owner", roleName: "Owner", rank: 400,
  sessionId: "session-1", sessionAccountId: "self", sessionAccountSetBy: "chosen",
};
const CONFIG = { identityUrl: "https://identity.example.test", identityApiBaseUrl: "", oauthClientId: "client", authEnabled: true, domain: "example.test" };
const TWO = [
  { accountId: "self", name: "Primary", primary: true, role: "owner" },
  { accountId: "acme", name: "Acme", primary: false, role: "viewer" },
];

function controller(accounts = TWO) {
  return { status: "ready", value: { accounts, sessionAccountId: "self", sessionAccountSetBy: "chosen" }, error: "", reload: vi.fn(async () => {}) };
}

function mount(layout: "desktop" | "phone" = "desktop") {
  resetIdsForTest();
  const storage = new Map<string, string>();
  const element = () => <Shell layout={layout} onSignOut={vi.fn()} access={ACCESS} config={CONFIG} ports={{
    store: new LocalDesktopStore({ getItem: key => storage.get(key) ?? null, setItem: (key, value) => { storage.set(key, value); } }),
    disableConnection: true,
    askTransport: new StubAskTransport(),
    askVoice: null,
  }} />;
  const view = render(element());
  return { ...view, refresh: () => view.rerender(element()) };
}

afterEach(() => {
  cleanup();
  installSeededAccess("owner");
});

describe("the account name in shell chrome", () => {
  it("opens Profile > Accounts just left of the picture for a multi-account person", async () => {
    h.accounts = controller();
    mount();
    const account = await screen.findByRole("button", { name: "Primary: switch accounts" });
    const profile = screen.getByRole("button", { name: "Open Profile" });
    expect(account.compareDocumentPosition(profile) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    fireEvent.click(account);
    const window = await screen.findByRole("dialog", { name: "Profile" });
    expect(within(window).getByRole("button", { name: "Accounts" }).getAttribute("aria-current")).toBe("page");
    expect(await within(window).findByText("Choose which account this session acts in.")).toBeTruthy();
  });

  it("opens Accounts when the list arrives AFTER the shell actions mounted", async () => {
    h.accounts = { status: "reading", value: null, error: "", reload: vi.fn(async () => {}) };
    const view = mount();
    expect(screen.queryByRole("button", { name: "Primary: switch accounts" })).toBeNull();
    h.accounts = controller();
    view.refresh();
    fireEvent.click(await screen.findByRole("button", { name: "Primary: switch accounts" }));
    const window = await screen.findByRole("dialog", { name: "Profile" });
    expect(within(window).getByRole("button", { name: "Accounts" }).getAttribute("aria-current")).toBe("page");
    expect(screen.queryByRole("dialog", { name: "Accounts" })).toBeNull();
  });

  it("shows no account name or Accounts section for one account", async () => {
    h.accounts = controller(TWO.slice(0, 1));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Open Profile" }));
    const window = await screen.findByRole("dialog", { name: "Profile" });
    expect(screen.queryByRole("button", { name: "Primary: switch accounts" })).toBeNull();
    expect(within(window).queryByRole("button", { name: "Accounts" })).toBeNull();
  });

  it("keeps the shell account list reachable when Profile is denied", async () => {
    setEffectiveCapabilities([
      { verb: "read", resource: "app:identity", effect: "allow", source: "user" },
      { verb: "read", resource: "app:settings", effect: "allow", source: "user" },
      { verb: "read", resource: "app:profile", effect: "deny", source: "group" },
    ]);
    h.accounts = controller();
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Primary: switch accounts" }));
    const dialog = await screen.findByRole("dialog", { name: "Accounts" });
    expect(within(dialog).getByText("Choose which account this session acts in.")).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: "Profile" })).toBeNull();
    expect(screen.getByRole("button", { name: "Sign out" })).toBeTruthy();
  });

  it("uses the account as the phone home title and the app's own name inside it", async () => {
    h.accounts = controller();
    mount("phone");
    fireEvent.click(await screen.findByRole("button", { name: "Primary: switch accounts" }));
    expect(await screen.findByRole("button", { name: "Back to home" })).toBeTruthy();
    expect(document.querySelector(".os-phone-title")?.textContent).toBe("Profile");
    fireEvent.click(screen.getByRole("button", { name: "Back to home" }));
    expect(screen.getByRole("button", { name: "Primary: switch accounts" })).toBeTruthy();
  });
});
