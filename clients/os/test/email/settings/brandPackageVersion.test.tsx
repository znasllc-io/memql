import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { Row } from "@znasllc-io/memql-sdk-core/client";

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
const { fakeConnection, rowsResult, withSession } = await import("../harness");

// EMAIL -> SETTINGS -> BRAND, with a newer version of the package's brand.json
// waiting (email as code): the same quiet notice as a template's, under the
// title where a narrow window still shows it, and Use it and Dismiss on the bar while nothing here is being
// edited, held to the revision the page read.

type Conn = ReturnType<typeof fakeConnection>;

const WAITING = "A newer version from the package is waiting.";
const PNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";
const REVISION = "2026-11-01T10:00:00Z";
const THEME = {
  page: "#f6f3ed", canvas: "#ffffff", primary: "#1a625c", secondary: "#2f4f4f", accent: "#e9b949",
  tint: "#eef5f3", text: "#263638", muted: "#6b7a7c", headingFont: "Georgia", bodyFont: "Arial",
};
const KIT = {
  theme: THEME,
  logo: { src: PNG, alt: "Acme", href: "https://acme.example" },
  footer: { lines: ["Acme, 1 Main Street"], links: [{ label: "Preferences", href: "{{preferencesUrl}}" }, { label: "Unsubscribe", href: "{{unsubscribeUrl}}" }, { label: "View in browser", href: "{{viewUrl}}" }] },
};
const PENDING = { kit: { ...KIT, theme: { ...THEME, primary: "#123456" } }, contentHash: "b".repeat(64), at: "2026-11-25T09:00:00Z" };

function kitRow(over: Partial<Row> = {}): Row {
  return { id: "kit-self", ownerUserId: "v1:identity:user:me", accountId: "self", kit: KIT, createdAt: REVISION, pendingVersion: PENDING, ...over };
}

async function openBrand(connection: Conn) {
  h.connection = connection;
  const store = new LocalEmailSettingsStore({ getItem: () => null, setItem: () => {} });
  render(withSession(<EmailApp sectionId="settings" navigate={() => {}} askContext={() => {}} store={store} uploads={{ upload: vi.fn() }} />));
  const section = await screen.findByRole("region", { name: "Brand" });
  fireEvent.click(await within(section).findByText("Brand", { selector: ".os-row-name" }));
  await screen.findByRole("heading", { level: 3, name: "Brand" });
  await waitFor(() => expect(connection.query.campaignBrandPreview).toHaveBeenCalled());
}

const bar = () => screen.getByRole("group", { name: "What you can do with this" });
const barButtons = () => within(bar()).queryAllByRole("button").map((button) => button.textContent);

describe("a newer version of the brand from the package", () => {
  it("is said once under the title, before the kit's groups, and the bar offers Dismiss and Use it", async () => {
    const conn = fakeConnection({ brandKits: [kitRow()] });
    await openBrand(conn);
    const notice = await screen.findByText(WAITING);
    expect(screen.getAllByText(WAITING)).toHaveLength(1);
    const colours = screen.getByRole("region", { name: "Colours" });
    expect(notice.compareDocumentPosition(colours) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(barButtons()).toEqual(["Dismiss", "Use it"]);
  });

  it("Use it makes it current at the revision read, and the page shows the kit it became", async () => {
    const conn = fakeConnection({ brandKits: [kitRow()] });
    conn.query.campaignUsePackageVersion.mockImplementation(async () => {
      conn.query.brandKitForAccount.mockResolvedValue(rowsResult([kitRow({ kit: PENDING.kit, createdAt: "2026-11-25T10:00:00Z", pendingVersion: {} })]));
      return rowsResult([{ revision: "2026-11-25T10:00:00Z" }]);
    });
    await openBrand(conn);
    await screen.findByText(WAITING);
    await readTheBar();
    fireEvent.click(within(bar()).getByRole("button", { name: "Use it" }));
    await waitFor(() => expect(conn.query.campaignUsePackageVersion).toHaveBeenCalledWith({ accountId: "self", expectedRevision: REVISION }));
    await waitFor(() => expect(screen.queryByText(WAITING)).toBeNull());
    await waitFor(() => expect((screen.getByLabelText("Primary") as HTMLInputElement).value).toBe("#123456"));
    expect(barButtons()).toEqual([]);
  });

  it("Dismiss sets it aside at the revision read", async () => {
    const conn = fakeConnection({ brandKits: [kitRow()] });
    await openBrand(conn);
    await screen.findByText(WAITING);
    await readTheBar();
    fireEvent.click(within(bar()).getByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(conn.query.campaignDismissPackageVersion).toHaveBeenCalledWith({ accountId: "self", expectedRevision: REVISION }));
  });

  it("gives way to the person's own edit: Discard changes and Save, and the notice stays", async () => {
    const conn = fakeConnection({ brandKits: [kitRow()] });
    await openBrand(conn);
    await screen.findByText(WAITING);
    fireEvent.change(screen.getByLabelText("Primary"), { target: { value: "#abcdef" } });
    expect(barButtons()).toEqual(["Discard changes", "Save"]);
    expect(screen.getByText(WAITING)).toBeTruthy();
  });

  it("a refusal says so in the engine's words, and the acts come back", async () => {
    const conn = fakeConnection({ brandKits: [kitRow()] });
    conn.query.campaignUsePackageVersion.mockRejectedValueOnce(new Error("campaignUsePackageVersion: this brand changed; reload it before saving"));
    await openBrand(conn);
    await screen.findByText(WAITING);
    await readTheBar();
    fireEvent.click(within(bar()).getByRole("button", { name: "Use it" }));
    expect(await screen.findByText("The newer version wasn't used.")).toBeTruthy();
    expect(screen.getByText("this brand changed; reload it before saving")).toBeTruthy();
    expect(barButtons()).toEqual(["Dismiss", "Use it"]);
  });
});
