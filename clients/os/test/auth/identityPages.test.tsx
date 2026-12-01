import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { IdentityScreen } from "../../src/auth/IdentityScreen";

vi.mock("../../src/auth/AuthProvider", () => {
  const auth = { config: { identityUrl: "https://identity.example.test", identityApiBaseUrl: "", oauthClientId: "os" }, authSource: { bearer: async () => "user-bearer" }, status: "signed-in" };
  return { useAuth: () => auth };
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const pending = { ClientName: "MemQL Editor", ClientId: "memql-vscode", UserCode: "ABCD-2345", UserAgent: "Safari test", SourceIP: "203.0.113.1", ExpiresAt: "Later", RequestedAt: "Now", ClientSelfRegistered: true };

describe("native identity screens", () => {
  it("keeps approval evidence accessible and sends the chosen decision once on the OS origin", async () => {
    const fetcher = vi.fn(async (_url: URL, init?: RequestInit) => json(init?.method === "POST"
      ? { page: "device", data: { Done: true, DoneApproved: true } }
      : { page: "device", csrf: "pair", data: { Pending: pending } }));
    vi.stubGlobal("fetch", fetcher);
    render(<IdentityScreen initialPath="/device?user_code=ABCD-2345" />);
    await screen.findByRole("heading", { name: "Connect this device?" });
    expect(screen.getByText("ABCD-2345")).toBeTruthy();
    expect(screen.getByText(/name has not been verified/)).toBeTruthy();
    expect(screen.getByText("Safari test").closest("details")?.open).toBe(false);
    expect(screen.getByText("203.0.113.1")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Approve device" }));
    await screen.findByRole("heading", { name: "Device connected" });
    const posts = fetcher.mock.calls.filter(([, init]) => init?.method === "POST");
    expect(posts).toHaveLength(1);
    expect(posts[0]?.[0].origin).toBe(window.location.origin);
    expect(posts[0]?.[1]?.headers).toMatchObject({ "X-CSRF-Token": "pair", Authorization: "Bearer user-bearer" });
    expect(Object.fromEntries(posts[0]?.[1]?.body as URLSearchParams)).toEqual({ action: "approve", user_code: "ABCD-2345" });
    expect(screen.queryByRole("button", { name: "Approve device" })).toBeNull();
  });
  it("refreshes an expired security pair without automatically approving", async () => {
    let reads = 0;
    const fetcher = vi.fn(async (_url: URL, init?: RequestInit) => init?.method === "POST"
      ? json({ error: "Refresh this page to continue.", code: "csrf_expired" }, 403)
      : json({ page: "device", csrf: `pair-${++reads}`, data: { Pending: pending } }));
    vi.stubGlobal("fetch", fetcher);
    render(<IdentityScreen initialPath="/device?user_code=ABCD-2345" />);
    fireEvent.click(await screen.findByRole("button", { name: "Approve device" }));
    await screen.findByRole("alert");
    expect(screen.getByRole("button", { name: "Approve device" }).hasAttribute("disabled")).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Refresh page" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(fetcher.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1);
    expect(reads).toBe(2);
    expect(screen.getByRole("button", { name: "Approve device" }).hasAttribute("disabled")).toBe(false);
  });
  it("sends the emailed sign-in token as ml when Continue is pressed, once and on the OS origin", async () => {
    // identity reads the token from the form field "ml" and nothing else (handleAuthLanding).
    const landing = { Layout: { Title: "Confirm sign-in", BrandName: "MemQL" }, MagicToken: "emailed-token_9x", MaskedEmail: "m***@example.test", SameDevice: false, Approved: false, Problem: "", Message: "", Local: false };
    const fetcher = vi.fn(async (_url: URL, init?: RequestInit) => json(init?.method === "POST"
      ? { page: "landing", data: { ...landing, Layout: { Title: "Sign-in confirmed", BrandName: "MemQL" }, MagicToken: "", Approved: true } }
      : { page: "landing", csrf: "pair", data: landing }));
    vi.stubGlobal("fetch", fetcher);
    render(<IdentityScreen initialPath="/auth/complete?ml=emailed-token_9x" />);
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    await screen.findByRole("heading", { level: 1, name: "Sign-in confirmed" });
    const posts = fetcher.mock.calls.filter(([, init]) => init?.method === "POST");
    expect(posts).toHaveLength(1);
    expect(posts[0]?.[0].origin).toBe(window.location.origin);
    expect(posts[0]?.[0].pathname).toBe("/auth/landing");
    expect(posts[0]?.[1]?.headers).toMatchObject({ "X-CSRF-Token": "pair" });
    expect(Object.fromEntries(posts[0]?.[1]?.body as URLSearchParams)).toEqual({ ml: "emailed-token_9x" });
  });
  it("binds an invitation with Continue before it offers Accept, each posted once", async () => {
    // identity binds the invitation to this browser on intent=continue and
    // accepts only from that browser afterwards (component/identity/web/invitation.go).
    const invitation = { Code: "mql_inv_x", InviterName: "Ada", InviteeEmail: "bo@example.test", Role: "developer", ExpiresIn: "2 days" };
    let continued = false;
    const fetcher = vi.fn(async (url: URL, init?: RequestInit) => {
      if (init?.method !== "POST") return json({ page: "invitation", csrf: "pair", data: { ...invitation, Step: continued ? "accept" : "continue" } });
      const form = Object.fromEntries(init.body as URLSearchParams);
      if (form.intent === "continue") { continued = true; return json({ redirect: "/invitation?code=mql_inv_x" }); }
      return url.pathname === "/invitation/accept" ? json({ redirect: "/enroll?code=mql_enr_y" }) : json({});
    });
    vi.stubGlobal("fetch", fetcher);
    render(<IdentityScreen initialPath="/invitation?code=mql_inv_x" />);
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    expect(screen.queryByRole("button", { name: "Accept invitation" })).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "Accept invitation" }));
    expect(screen.queryByRole("button", { name: "Continue" })).toBeNull();
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => url.pathname === "/enroll")).toBe(true));
    const posts = fetcher.mock.calls.filter(([, init]) => init?.method === "POST");
    expect(posts.map(([url, init]) => [url.pathname, Object.fromEntries(init?.body as URLSearchParams)])).toEqual([
      ["/invitation/accept", { code: "mql_inv_x", intent: "continue" }],
      ["/invitation/accept", { code: "mql_inv_x" }],
    ]);
    expect(posts[0]?.[1]?.headers).toMatchObject({ "X-CSRF-Token": "pair" });
  });
  // REVIEW R4, FINDING 4. An invitation that names a role in an account says
  // which account and as what -- identity words the sentence (AccountSentence)
  // and this screen shows it -- instead of the cluster role, which for a new
  // owner or a client's invitee is viewer and says the opposite.
  it("says which account an invitation is for and as what, never the viewer role it carries", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ page: "invitation", csrf: "pair", data: {
      Code: "mql_inv_x", InviterName: "Ada", InviteeEmail: "bo@example.test", Role: "viewer", ExpiresIn: "2 days", Step: "continue",
      AccountSentence: "Ada has invited you to be the owner of Acme.",
    } })));
    render(<IdentityScreen initialPath="/invitation?code=mql_inv_x" />);
    expect(await screen.findByText("Ada has invited you to be the owner of Acme.")).toBeTruthy();
    expect(screen.getByText(/bo@example\.test/)).toBeTruthy();
    expect(screen.queryByText(/Role: viewer/)).toBeNull();
    expect(screen.queryByText(/invited bo@example\.test to join\./)).toBeNull();
  });
  it("offers neither step on an invitation refused in this browser", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ page: "invitation", data: {
      Rejection: "bound-elsewhere", Heading: "Finish in the browser you continued with", Message: "For safety.", NextStep: "Open it there.",
    } }, 403)));
    render(<IdentityScreen initialPath="/invitation?code=mql_inv_x" />);
    await screen.findByRole("heading", { level: 1, name: "Finish in the browser you continued with" });
    expect(screen.queryByRole("button", { name: "Continue" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Accept invitation" })).toBeNull();
  });
  it.each([
    ["check_email", { Email: "owner@example.test", ExpiresIn: "10 minutes" }, "Check your email"],
    ["landing", { Approved: true }, "Sign-in confirmed"],
    ["enroll", { LiveHeading: "Recover your account", AccountLabel: "Owner", AuthScheme: "Recovery" }, "Recover your account"],
    ["enroll", { Heading: "Link expired", Rejection: "expired", Message: "Request a new link." }, "Link expired"],
    ["invitation", { Heading: "Accept invitation", InviterName: "Ada" }, "Accept invitation"],
    ["logout_complete", {}, "You’re signed out"],
    ["setup_resume", { Local: true, HasProof: true }, "Resume ownership setup"],
    ["error", { Heading: "Access unavailable", Message: "Contact your administrator." }, "Access unavailable"],
    ["device", { Done: true, DoneApproved: false }, "Request denied"],
    ["legal_view", { Layout: { Title: "Privacy", BrandName: "MemQL" }, Body: "## Your data\n\nPrivacy content." }, "Privacy"],
  ])("renders %s in the shared branded frame with an accessible heading", async (page, data, title) => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ page, data })));
    const { container } = render(<IdentityScreen initialPath="/test-entry" />);
    await screen.findByRole("heading", { level: 1, name: title });
    expect(screen.getByRole("main", { name: title })).toBeTruthy();
    expect(screen.getAllByRole("group", { name: "Color theme" })).toHaveLength(1);
    expect(container.querySelector(".os-identity-brand svg")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Return to MemQL OS" })).toBeTruthy();
    if (page === "enroll" && "Rejection" in data) expect(screen.queryByRole("button", { name: "Add passkey" })).toBeNull();
  });
  it("shows a legal document's version and effective date above the text", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ page: "legal_view", data: {
      Layout: { Title: "Terms of Service", BrandName: "MemQL" }, Body: "## 1. Accepting these terms\n\nYou accept these terms when you sign in.",
      Version: "2.0.0", EffectiveDate: "2026-11-09",
    } })));
    render(<IdentityScreen initialPath="/legal/tos" />);
    await screen.findByRole("heading", { level: 1, name: "Terms of Service" });
    expect(screen.getByText("Version 2.0.0, effective 2026-11-09")).toBeTruthy();
    expect(screen.getByRole("heading", { level: 2, name: "1. Accepting these terms" })).toBeTruthy();
  });
  it("leaves theme selection to the OS when identity is embedded", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ page: "me/profile", data: { Profile: { Name: "Ada" } } })));
    render(<IdentityScreen initialPath="/me/profile" embedded />);
    await screen.findByText("Ada");
    expect(screen.queryByRole("group", { name: "Color theme" })).toBeNull();
  });
});
