import { describe, expect, it, vi } from "vitest";
import {
  buildCatalog,
  directorySearch,
  operationPurpose,
} from "../src/catalog";
import type { Place } from "../src/navigation";
import { title, toolsOf } from "../src/scene";

const apps = new Map([
  ["cluster", "Cluster"],
  ["fleet", "Fleet"],
]);
const names = [
  "clusterNodeTypes",
  "clusterNodes",
  "clusterSpawnEvents",
  "staleClusterNodes",
  "nodesForDeployment",
  "nodesNotInDeployment",
  "existingCluster",
  "createAgent",
  "createAgentAuthorization",
];
const tools = toolsOf({
  tools: names.map((name, i) => ({
    name,
    x_memql: {
      app: "cluster",
      kind: i < 7 ? "query" : "mutation",
      qualified: (i < 7 ? "cluster." : "agents.") + name,
    },
    description:
      i < 7
        ? "Returns all cluster node rows (CLI dedupes to latest per id)"
        : "Create a new AI agent template. The SeedMaterializer implementation...",
  })),
});
type Catalog = Extract<Place, { type: "apps" | "context" }>;
function visit(start: Catalog, available = tools, registry = apps) {
  let place = start;
  const selected = vi.fn();
  const render = () =>
    buildCatalog(
      place,
      registry,
      available,
      (next) => {
        place = next as Catalog;
      },
      selected,
    );
  return { render, selected, place: () => place };
}

describe("browsing an authorized Meli catalog", () => {
  it("opens real UTCP subjects before exposing tools and preserves the target when drilling in", () => {
    const c = visit({ type: "context", app: "cluster", receiptId: "session" });
    const overview = c.render().view;
    const branches = overview.entries![0]!.diagram!.branches;
    expect(branches.map((b) => [b.label, b.count])).toEqual([
      ["Agents", 2],
      ["Cluster", 7],
    ]);
    expect(overview.entries).toHaveLength(1);
    branches[0]!.open();
    expect(c.place().receiptId).toBe("session");
    const detail = c.render().view;
    expect(
      detail.entries!.find((r) => r.title === title("createAgent"))?.detail,
    ).toBe("Plan with agent");
    detail.entries!.find((r) => r.title === title("createAgent"))!.action!();
    expect(c.selected).toHaveBeenCalledWith(tools[7]);
    expect(JSON.stringify(detail)).not.toContain("SeedMaterializer");
    expect(operationPurpose(tools[1]!)).toBe("Returns all cluster node rows.");
    expect(operationPurpose(tools[7]!)).toBe("Create a new AI agent template.");
  });
  it("appends only requested batches and restores earlier batches through the same semantic action", () => {
    const c = visit({ type: "context", app: "cluster", topic: "Cluster" });
    const first = c.render();
    expect(first.view.entries!.filter((r) => r.action)).toHaveLength(6);
    expect(first.view.receipt?.anchor).toBe("batch-0");
    expect(first.input("next 1")).toBe(true);
    const second = c.render();
    expect(
      second.view.entries!.filter((r) => r.kind === "divider"),
    ).toHaveLength(1);
    expect(second.view.entries!.filter((r) => r.action)).toHaveLength(7);
    expect(second.view.receipt?.anchor).toBe("batch-1");
    second.view.actions!.find((a) => a.label.startsWith("Previous"))!.invoke();
    expect(c.render().view.receipt?.anchor).toBe("batch-0");
  });
  it("keeps Search available and delegates spoken paging to the displayed layout", () => {
    const open = vi.fn(),
      step = vi.fn(() => false);
    const catalog = buildCatalog(
      { type: "apps" },
      new Map([["fleet", "Fleet"]]),
      [],
      open,
      vi.fn(),
      step,
    );
    expect(catalog.view.actions?.map((a) => a.label)).toEqual(["Search"]);
    expect(catalog.input("next 3")).toBe(true);
    expect(catalog.input("previous")).toBe(true);
    expect(catalog.input("show more")).toBe(true);
    expect(catalog.input("show 12 apps")).toBe(true);
    expect(catalog.input("give me the next 10")).toBe(true);
    expect(step.mock.calls).toEqual([
      ["next", 3],
      ["previous", undefined],
      ["next", undefined],
      ["show", 12],
      ["next", 10],
    ]);
    expect(open).not.toHaveBeenCalled();
    catalog.view.actions![0]!.invoke();
    expect(open).toHaveBeenCalledWith({ type: "apps", finding: true });
  });
  it("accepts Search and the legacy find-app voice command, registers local edges, and resets the page", () => {
    const c = visit({ type: "apps", page: 2, receiptId: "origin" });
    expect(c.render().input("search apps for Fleet")).toBe(true);
    expect(c.render().directory?.ids).toEqual(["fleet"]);
    expect(c.place()).toMatchObject({
      search: "Fleet",
      start: 0,
      receiptId: "origin",
    });
    expect(c.render().input("clear search")).toBe(true);
    expect(c.render().directory?.ids).toEqual(["cluster", "fleet"]);
    expect(c.render().input("find app")).toBe(true);
    expect(c.render().view.command?.placeholder).toBe("Search apps…");
    c.render().view.command!.cancel();
    expect(c.render().view.command).toBeUndefined();
    expect(c.render().input("find app Cluster")).toBe(true);
    expect(c.render().directory?.ids).toEqual(["cluster"]);
    const open = vi.fn(),
      step = vi.fn(() => true);
    const settings = directorySearch({ type: "settings" }, open);
    expect(settings.input("search for workspace", step)).toBe(true);
    expect(open).toHaveBeenLastCalledWith({
      type: "settings",
      search: "workspace",
      finding: false,
    });
    expect(settings.input("next 2")).toBe(false);
    expect(settings.input("why did integration tests fail?", step)).toBe(false);
  });
  it("filters the full authorized catalog across subjects, supports new apps, and hides removed operations", () => {
    const c = visit({ type: "context", app: "cluster" });
    c.render()
      .view.actions!.find((a) => a.label === "Find operation")!
      .invoke();
    c.render().view.command!.submit("nodes for deployment");
    expect(c.render().input("find why integration tests failed")).toBe(false);
    const match = c.render().view.entries!.filter((r) => r.action);
    expect(match.map((r) => r.title)).toEqual([title("nodesForDeployment")]);
    const denied = visit(
      { type: "context", app: "cluster", search: "nodes for deployment" },
      tools.filter((t) => t.name !== "nodesForDeployment"),
    );
    expect(denied.render().view.entries).toHaveLength(0);
    const registry = new Map(
      Array.from({ length: 17 }, (_, i) => ["new" + i, "New app " + i]),
    );
    const browser = visit({ type: "apps" }, [], registry);
    expect(browser.render().directory?.ids).toHaveLength(17);
    expect(browser.render().view.actions?.map((a) => a.label)).toEqual([
      "Search",
    ]);
    expect(browser.render().view.entries).toEqual([]);
    expect(browser.render().input("find app new app 12")).toBe(true);
    expect(browser.render().directory?.ids).toEqual(["new12"]);
    expect(browser.render().directory?.clearFilter?.label).toBe("Clear filter");
    expect(browser.place()).toMatchObject({
      type: "apps",
      search: "new app 12",
    });
  });
});
