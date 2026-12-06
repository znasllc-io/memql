import { render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ connection: null as unknown }));
vi.mock("../../src/live/connection", () => ({ useOsConnection: () => h.connection }));

import { DeployablePage } from "../../src/apps/deployables/page/DeployablePage";
import { VisitPage } from "../../src/apps/deployables/page/VisitPage";
import { VisitSiteButton } from "../../src/apps/deployables/page/VisitSiteButton";
import { ALL_PARTS, NO_PARTS } from "../../src/apps/deployables/parts";
import { readinessFromRow } from "../../src/apps/deployables/preview/rows";
import { siteFromRow } from "../../src/apps/deployables/rows";
import { SHOP, click, fakeConnection, previewReadinessRow, withSession } from "./harness";

const SHOP_ROW = { ...SHOP, previewBinding: { storeId: "store-example-dev" } };
const site = siteFromRow(SHOP_ROW);
const READY_ROW = previewReadinessRow({
  siteId: site.id, bundleRef: site.bundleRef, candidateRef: "blob://sites/site-shop/v2/", hasCandidate: true,
  storeId: "store-example", storeDomain: "example.myshopify.com",
  previewStoreId: "store-example-dev", previewStoreDomain: "example-dev.myshopify.com",
  testingUrl: `https://test--${site.hostname}/`, sandboxMember: true, canVisitSandbox: true, canPreview: true, previewRefusal: { code: "", message: "", remedy: "" },
});
const ready = readinessFromRow(READY_ROW);

function mount(over: Partial<Parameters<typeof VisitPage>[0]> = {}) {
  const connection = fakeConnection({});
  h.connection = connection;
  const onOpenStore = vi.fn();
  render(withSession(<VisitPage site={site} can={ALL_PARTS} readiness={ready} readinessError="" onWritten={vi.fn()} onOpenStore={onOpenStore} {...over} />));
  return { connection, onOpenStore };
}

/** The trail a page's Head names, crumb by crumb. */
function crumbs(page: HTMLElement): string[] {
  return within(within(page).getByRole("navigation", { name: "Breadcrumbs" })).getAllByRole("listitem").map((item) => (item.textContent ?? "").trim());
}

afterEach(() => vi.restoreAllMocks());

// VISIT IS A PAGE (the owner, 2026-11-08; design record
// 2026-11-08-site-and-email-statistics, section 10). It used to ask in a
// dialog over the deployable's page; it takes that page's place now, under a
// trail naming where the person is, and Back steps out of it.
describe("Visit on a storefront", () => {
  it("opens a page in the deployable's place with Testing and Production, and no dialog", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    h.connection = fakeConnection({ sites: [SHOP_ROW], previewReadiness: { [site.id]: READY_ROW } });
    render(withSession(<DeployablePage site={site} pkg={null} credentials={[]} viewerUserId="u-me" nameOf={() => ""} can={ALL_PARTS} clusterDomain="memql.example.com" onBack={vi.fn()} />));
    const deployable = await screen.findByRole("region", { name: "Deployable shop.memql.example.com" });
    await click(within(deployable).getByRole("button", { name: "Visit Storefront" }));

    const visit = await screen.findByRole("region", { name: "Visit for shop.memql.example.com" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByRole("region", { name: "Deployable shop.memql.example.com" })).toBeNull();
    expect(crumbs(visit)).toEqual(["Deployables", "Storefront", "Visit"]);
    expect((await within(visit).findByRole("button", { name: "Open testing website" })).textContent).toContain("example-dev.myshopify.com");
    expect(within(visit).getByRole("button", { name: "Open production website" }).textContent).toContain("example.myshopify.com");
    expect(open).not.toHaveBeenCalled();

    await click(within(visit).getByRole("button", { name: "Back to Storefront" }));
    expect(await screen.findByRole("region", { name: "Deployable shop.memql.example.com" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Visit for shop.memql.example.com" })).toBeNull();
  });
});

describe("the Visit control", () => {
  it("on a storefront, asks for the Visit page and opens no dialog", async () => {
    const onOpenVisit = vi.fn();
    render(withSession(<VisitSiteButton site={site} name="Storefront" onOpenVisit={onOpenVisit} />));
    const visit = screen.getByRole("button", { name: "Visit Storefront" });
    expect(visit.getAttribute("aria-haspopup")).toBeNull();
    await click(visit);
    expect(onOpenVisit).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("opens the same destination chooser on a static website", async () => {
    const onOpenVisit = vi.fn();
    render(withSession(<VisitSiteButton site={{ ...site, kind: "static" }} name="Website" onOpenVisit={onOpenVisit} />));
    await click(screen.getByRole("button", {name:"Visit Website"}));
    expect(onOpenVisit).toHaveBeenCalledOnce();
  });
});

describe("storefront visit destinations", () => {
  it("offers Testing and Production with their own store, without opening the public site immediately", () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    mount();
    expect(screen.getByRole("button", { name: "Open testing website" }).textContent).toContain("example-dev.myshopify.com");
    expect(screen.getByRole("button", { name: "Open production website" }).textContent).toContain("example.myshopify.com");
    expect(open).not.toHaveBeenCalled();
  });

  it("opens an existing testing version at the stable sandbox URL without changing the candidate or store", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    const { connection } = mount();
    await click(screen.getByRole("button", { name: "Open testing website" }));
    expect(open).toHaveBeenCalledWith(ready.testingUrl, "_blank", "noopener,noreferrer");
    expect(connection.callsNamed("setSiteCandidate")).toHaveLength(0);
    expect(connection.callsNamed("updateSiteStoreBinding")).toHaveLength(0);
    expect(connection.callsNamed("promoteSiteCandidate")).toHaveLength(0);
    // A page is where the person is: opening the website leaves it standing.
    expect(screen.getByRole("button", { name: "Open production website" })).toBeTruthy();
  });

  it("starts testing the published build when only a sandbox has been assigned", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    const { connection } = mount({ readiness: { ...ready, hasCandidate: false, candidateRef: "", canPreview: true } });
    await click(screen.getByRole("button", { name: "Open testing website" }));
    expect(open).toHaveBeenCalledWith(ready.testingUrl, "_blank", "noopener,noreferrer");
    expect(connection.callsNamed("setSiteCandidate")).toHaveLength(0);
    expect(connection.callsNamed("sitePreviewOpen")).toHaveLength(0);
  });

  it("opens the sandbox for a member without the preview management capability", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    mount({ can: NO_PARTS });
    await click(screen.getByRole("button", { name: "Open testing website" }));
    expect(open).toHaveBeenCalledWith(ready.testingUrl, "_blank", "noopener,noreferrer");
  });

  it("opens Production directly and makes no cluster write", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    const { connection } = mount();
    await click(screen.getByRole("button", { name: "Open production website" }));
    expect(open).toHaveBeenCalledWith(`https://${site.hostname}/`, "_blank", "noopener,noreferrer");
    expect(connection.callsNamed("sitePreviewOpen")).toHaveLength(0);
    expect(connection.callsNamed("setSiteCandidate")).toHaveLength(0);
  });

  it("opens an unconnected Testing website as design preview without asking for a version or store", async () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    const { connection } = mount({ readiness: { ...ready, previewStoreId: "", previewStoreDomain: "", hasCandidate: false, candidateRef: "" } });
    expect(screen.getByRole("button", { name: "Open testing website" }).textContent).toContain("Design preview");
    await click(screen.getByRole("button", { name: "Open testing website" }));
    expect(open).toHaveBeenCalledWith(ready.testingUrl, "_blank", "noopener,noreferrer");
    expect(connection.callsNamed("sitePreviewOpen")).toHaveLength(0);
    expect(connection.callsNamed("setSiteCandidate")).toHaveLength(0);
  });

  it("does not offer testing without permission or production before publication", () => {
    mount({ can: ALL_PARTS, readiness: { ...ready, sandboxMember: false, canVisitSandbox: false }, site: { ...site, status: "draft" } });
    expect(screen.getByText("Sandbox")).toBeTruthy();
    expect(screen.getByText("Production")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Open testing website" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Open production website" })).toBeNull();
  });

  it("says why Testing needs attention, with the way to the store for whoever holds it", async () => {
    const refusal = { code: "no_preview_binding", message: "this storefront has no development store on its preview binding.", remedy: "" };
    const { onOpenStore } = mount({ readiness: { ...ready, canVisitSandbox: false, previewRefusal: refusal } });
    expect(screen.getByText("Testing needs attention.")).toBeTruthy();
    await click(screen.getByRole("button", { name: "Open store settings" }));
    expect(onOpenStore).toHaveBeenCalledTimes(1);
  });
});

// CALLS ON THE SANDBOX. The edge answers a sandbox's calls routes 404 unless
// the installation maps that website to a sandbox runtime
// (MEMQL_CALLS_DESTINATIONS), and only the engine knows the mapping, so
// readiness says it: `sandboxCalls`, present only while the deployable's calls
// are on. The page says it once, under the destinations, and only when the
// answer is no.
describe("calls on the sandbox", () => {
  const NOTE = "Calls are not available on the sandbox.";
  const callsSite = { ...site, kind: "spa", calls: true };

  it("reads the engine's answer, and its absence as nothing to say", () => {
    expect(readinessFromRow({ ...READY_ROW, sandboxCalls: false }).sandboxCalls).toBe(false);
    expect(readinessFromRow({ ...READY_ROW, sandboxCalls: true }).sandboxCalls).toBe(true);
    expect(readinessFromRow(READY_ROW).sandboxCalls).toBeNull();
  });

  it("says calls are not available when the sandbox has no calls runtime", () => {
    mount({ site: callsSite, readiness: readinessFromRow({ ...READY_ROW, sandboxCalls: false }) });
    expect(screen.getByText(NOTE)).toBeTruthy();
  });

  it("says nothing when the sandbox opens calls", () => {
    mount({ site: callsSite, readiness: readinessFromRow({ ...READY_ROW, sandboxCalls: true }) });
    expect(screen.queryByText(NOTE)).toBeNull();
  });

  it("says nothing when the engine reports nothing about calls", () => {
    mount({ site: callsSite, readiness: readinessFromRow(READY_ROW) });
    expect(screen.queryByText(NOTE)).toBeNull();
  });

  it("tells a member who may only visit the sandbox", () => {
    const visitOnly = readinessFromRow({
      siteId: site.id, testingUrl: `https://test--${site.hostname}/`,
      sandboxMember: true, visitOnly: true, canVisitSandbox: true, sandboxCalls: false,
    });
    mount({ site: callsSite, can: NO_PARTS, readiness: visitOnly });
    expect(screen.getByRole("button", { name: "Open testing website" })).toBeTruthy();
    expect(screen.getByText(NOTE)).toBeTruthy();
  });
});
