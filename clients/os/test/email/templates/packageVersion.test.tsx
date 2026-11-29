import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { readTheBar } from "../../readTheBar";

const h = vi.hoisted(() => ({ connection: null as unknown }));

vi.mock("../../../src/live/connection", () => ({
  useOsConnection: () => h.connection,
  bridgePathFor: (base: string) => base + "_memql/ws",
  osBridgePath: "/_memql/ws",
}));

vi.mock("../../../src/auth/context", () => ({
  useAuthSource: () => ({ bearer: async () => "test-token", refresh: async () => {} }),
}));

const { EmailApp } = await import("../../../src/apps/email/EmailApp");
const { LocalEmailSettingsStore } = await import("../../../src/apps/email/settings");
const { templateActs } = await import("../../../src/apps/email/templates/templateActs");
const { templateFromRow, templateRecordFromRow } = await import("../../../src/apps/email/rows");
const { fakeConnection, rowsResult, templateRow, withSession } = await import("../harness");

// A NEWER VERSION FROM THE PACKAGE (email as code): a template a package made
// can carry the version of its file a deploy could not write over it. The page
// says so once, in a quiet notice above the email, and the bar offers Use it
// and Dismiss, each held to the revision the page read. The list row says
// nothing about it.

type Conn = ReturnType<typeof fakeConnection>;

const TEMPLATE = "v1:campaigns:template";
const WAITING = "A newer version from the package is waiting.";
const REVISION = "2026-11-20T08:00:00Z";
const DOCUMENT = { subject: "Glad you're here", layout: "builtin:article", blocks: [{ id: "intro", type: "text", text: "Hello" }] };
const PENDING = { name: "Welcome", document: { ...DOCUMENT, subject: "Glad you're back" }, contentHash: "a".repeat(64), at: "2026-11-25T09:00:00Z" };
const RENDERED = { subject: "Glad you're here", html: "<p>Hello</p>", text: "Hello", issues: [] };

function mount(connection: Conn) {
  h.connection = connection;
  const store = new LocalEmailSettingsStore({ getItem: () => null, setItem: () => {} });
  return render(withSession(<EmailApp sectionId="templates" navigate={vi.fn()} askContext={() => {}} store={store} uploads={{ upload: vi.fn() }} />));
}

async function openPage(name: string) {
  fireEvent.click(await screen.findByText(name));
  await screen.findByRole("heading", { level: 3, name });
}

const bar = () => screen.getByRole("group", { name: "What you can do with this" });
const barWord = () => bar().querySelector(".os-actbar-word")?.textContent ?? "";
const press = (name: string) => fireEvent.click(within(bar()).getByRole("button", { name }));
const barActs = () =>
  within(bar())
    .queryAllByRole("button")
    .map((button) => [button.textContent, button.classList.contains("os-actbar-text") ? "text" : (button.getAttribute("data-tone") ?? "quiet")]);

function waitingTemplate(over: Record<string, unknown> = {}) {
  const row = templateRow({ id: "t1", name: "Welcome", status: "draft", createdAt: REVISION, ...over });
  const conn = fakeConnection({ templates: [row], templateContent: { t1: { document: DOCUMENT, pendingVersion: PENDING } }, render: RENDERED });
  return { row, conn };
}

afterEach(() => {
  localStorage.clear();
});

describe("a newer version from the package", () => {
  it("is said once, above the email, and the bar offers Use it and Dismiss", async () => {
    const { conn } = waitingTemplate();
    mount(conn);
    await openPage("Welcome");
    const notice = await screen.findByText(WAITING);
    const tabs = screen.getByRole("navigation", { name: "Preview" });
    expect(notice.compareDocumentPosition(tabs) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getAllByText(WAITING)).toHaveLength(1);
    expect(barActs()).toEqual([["Open in editor", "quiet"], ["Dismiss", "text"], ["Use it", "primary"]]);
  });

  it("Use it makes it current, at the revision the page read, and the page follows", async () => {
    const { row, conn } = waitingTemplate();
    mount(conn);
    await openPage("Welcome");
    await screen.findByText(WAITING);
    await readTheBar();
    press("Use it");
    await waitFor(() => expect(conn.query.campaignUsePackageVersion).toHaveBeenCalledTimes(1));
    expect(conn.query.campaignUsePackageVersion.mock.calls[0]![0]).toEqual({ templateId: "t1", expectedRevision: REVISION });
    expect(conn.query.campaignDismissPackageVersion).not.toHaveBeenCalled();
    await waitFor(() => expect(barWord()).toBe("Using it"));
    // The change arrives: a new revision, nothing waiting.
    conn.query.templateById.mockResolvedValue(rowsResult([{ ...row, createdAt: "2026-11-25T10:00:00Z", textBody: "", htmlBody: "", document: PENDING.document, pendingVersion: {} }]));
    act(() => conn.subscriptions.emit(TEMPLATE, { ...row, createdAt: "2026-11-25T10:00:00Z" }));
    await waitFor(() => expect(screen.queryByText(WAITING)).toBeNull());
    expect(barActs()).toEqual([["Archive", "text"], ["Open in editor", "primary"]]);
  });

  it("Dismiss sets it aside, at the revision the page read", async () => {
    const { conn } = waitingTemplate({ status: "ready" });
    mount(conn);
    await openPage("Welcome");
    await screen.findByText(WAITING);
    await readTheBar();
    press("Dismiss");
    await waitFor(() => expect(conn.query.campaignDismissPackageVersion).toHaveBeenCalledTimes(1));
    expect(conn.query.campaignDismissPackageVersion.mock.calls[0]![0]).toEqual({ templateId: "t1", expectedRevision: REVISION });
    await waitFor(() => expect(barWord()).toBe("Dismissing"));
  });

  it("a refusal says so in the engine's words, and the acts come back", async () => {
    const { conn } = waitingTemplate({ status: "ready" });
    conn.query.campaignUsePackageVersion.mockRejectedValueOnce(new Error("campaignUsePackageVersion: fix these before publishing: Add an unsubscribe link ({{unsubscribeUrl}}) to the footer."));
    mount(conn);
    await openPage("Welcome");
    await screen.findByText(WAITING);
    await readTheBar();
    press("Use it");
    expect(await screen.findByText("The newer version wasn't used.")).toBeTruthy();
    expect(screen.getByText("fix these before publishing: Add an unsubscribe link ({{unsubscribeUrl}}) to the footer.")).toBeTruthy();
    expect(barActs()).toEqual([["Open in editor", "quiet"], ["Dismiss", "text"], ["Use it", "primary"]]);
  });

  it("says nothing once a version was used or dismissed, and the list row is the same", async () => {
    const row = templateRow({ id: "t1", name: "Welcome", status: "draft", createdAt: REVISION });
    const conn = fakeConnection({ templates: [row], templateContent: { t1: { document: DOCUMENT, pendingVersion: {} } }, render: RENDERED });
    mount(conn);
    const listed = (await screen.findByText("Welcome")).closest("li")?.textContent;
    await openPage("Welcome");
    await waitFor(() => expect(conn.query.templateById).toHaveBeenCalled());
    expect(screen.queryByText(WAITING)).toBeNull();
    expect(barActs()).toEqual([["Archive", "text"], ["Open in editor", "primary"]]);
    expect(listed).not.toMatch(/newer|waiting|package/i);
  });

  it("is a version only with a content hash, and never comes before Restore or Cancel", () => {
    const record = (pending: unknown) => templateRecordFromRow({ ...templateRow({ id: "t1" }), document: DOCUMENT, pendingVersion: pending } as never);
    expect(record(PENDING).pendingVersion?.contentHash).toBe(PENDING.contentHash);
    expect(record({}).pendingVersion).toBeNull();
    expect(record(undefined).pendingVersion).toBeNull();
    const ids = (over: Record<string, unknown>) => templateActs(templateFromRow(templateRow({ id: "t1", ...over })), "", "me", true).map((spec) => spec.id);
    expect(ids({ status: "archived" })).toEqual(["restore"]);
    expect(ids({ status: "draft", composition: { state: "writing" } })).toEqual(["cancel-composition"]);
    expect(ids({ status: "ready" })).toEqual(["open-editor", "dismiss-version", "use-version"]);
  });
});
