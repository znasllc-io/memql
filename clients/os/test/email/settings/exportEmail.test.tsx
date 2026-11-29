import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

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

// EMAIL -> SETTINGS -> PACKAGE -> EXPORT EMAILS (email as code): the
// organization's whole email/ folder, every template that is not archived and
// the brand kit with their pictures, downloaded as email.zip for the package
// the section has loaded, to review and commit beside the manifest it exports.
// With no package loaded there is no package for the files to belong to, and
// the act is absent.

type Conn = ReturnType<typeof fakeConnection>;

const MANIFEST = { formatVersion: 1, name: "fylo", deployables: [] };

function mount(connection: Conn) {
  h.connection = connection;
  const store = new LocalEmailSettingsStore({ getItem: () => null, setItem: () => {} });
  render(withSession(<EmailApp sectionId="settings" navigate={() => {}} askContext={() => {}} store={store} uploads={{ upload: vi.fn() }} />));
}

function withPackage(): Conn {
  const conn = fakeConnection();
  conn.query.packageCampaigns.mockImplementation(async () => rowsResult([{ status: "installed", manifest: MANIFEST }]));
  return conn;
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("Export emails", () => {
  it("downloads the organization's email folder as email.zip, for the loaded package", async () => {
    const conn = withPackage();
    const created = vi.spyOn(URL, "createObjectURL").mockImplementation(() => "blob:email-export");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
    const clicked: string[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push(this.download);
    });
    mount(conn);
    const exportIt = await screen.findByRole("button", { name: "Export emails" });
    expect(exportIt.parentElement).toBe(screen.getByRole("button", { name: "Export configuration" }).parentElement);
    fireEvent.click(exportIt);
    await waitFor(() => expect(conn.query.campaignExportEmail).toHaveBeenCalledTimes(1));
    expect(conn.query.campaignExportEmail.mock.calls[0]![0]).toEqual({ accountId: "self", package: "fylo", brandKit: true, asZip: true });
    await waitFor(() => expect(clicked).toEqual(["email.zip"]));
    const blob = created.mock.calls[0]![0] as Blob;
    expect(blob.type).toBe("application/zip");
    expect(await screen.findByText("Emails exported. Review them and commit email/ beside memql-package.yaml.")).toBeTruthy();
  });

  it("says the engine's sentence when the export is refused, and downloads nothing", async () => {
    const conn = withPackage();
    conn.query.campaignExportEmail.mockRejectedValueOnce(new Error("campaignExportEmail: Too much to export at once. Export templates one at a time."));
    const created = vi.spyOn(URL, "createObjectURL").mockImplementation(() => "blob:email-export");
    mount(conn);
    fireEvent.click(await screen.findByRole("button", { name: "Export emails" }));
    expect(await screen.findByText("The emails weren't exported.")).toBeTruthy();
    expect(screen.getByText("Too much to export at once. Export templates one at a time.")).toBeTruthy();
    expect(created).not.toHaveBeenCalled();
  });

  it("is absent until a package is loaded", async () => {
    const conn = fakeConnection();
    mount(conn);
    await screen.findByRole("button", { name: "Load package" });
    await waitFor(() => expect(conn.query.packageCampaigns).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Export emails" })).toBeNull();
  });
});
