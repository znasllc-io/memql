import { describe, expect, it, vi } from "vitest";
import {
  buildCatalog,
  directorySearch,
  operationLabel,
  operationMode,
  operationPurpose,
} from "../src/catalog";
import { Journey, type Place } from "../src/navigation";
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
      undefined,
      offset => { place = {...place,start:offset}; },
    );
  return { render, selected, place: () => place };
}

describe("browsing an authorized Meli catalog", () => {
  it("reopens the same workspace from any row offset or saved layout of its originating Settings group", () => {
    const workspace = "workspace";
    const destinations = new Map([[workspace, {label:"Workspace settings", noun:"Operations"}]]);
    let place: Extract<Place, {type:"settings"}> = {type:"settings", start:4, searches:{active:0, groups:[
      {query:"", start:4},
      {query:"", start:2, destination:workspace, after:{group:"search-0/layout-2aa985df-2a68-4152-b467-28979abfc051", start:1}},
      {query:"theme", root:0, start:0},
    ]}};
    const search = () => directorySearch(place, next => {place = next as typeof place;}, destinations);
    search().openDestination!(workspace, {group:"search-0", start:4});
    expect(place.searches!.groups).toHaveLength(3);
    expect(place.searches!.active).toBe(1);
    expect(place.start).toBe(2);
    search().pagination!.trail.groups[0]!.open();
    search().openDestination!(workspace, {group:"search-0", start:0});
    expect(place.searches!.active).toBe(1);
    expect(place.searches!.groups).toHaveLength(3);
    search().pagination!.trail.groups[2]!.open();
    search().openDestination!(workspace, {group:"search-2", start:0});
    expect(place.searches!.active).toBe(3);
    expect(place.searches!.groups).toHaveLength(4);
  });

  it("opens real UTCP subjects before exposing tools and preserves the target when drilling in", () => {
    const c = visit({ type: "context", app: "cluster", receiptId: "session" });
    const overview = c.render().view;
    const section = overview.deck!.sections![0]!;
    if (!("diagram" in section)) throw Error("Expected a topic diagram");
    const branches = section.diagram.branches;
    expect(branches.map((b) => [b.label, b.count])).toEqual([
      ["Agents", 2],
      ["Cluster", 7],
    ]);
    expect(overview.deck!.sections).toHaveLength(1);
    branches[0]!.open();
    expect(c.place().receiptId).toBe("session");
    const detail = c.render().view;
    expect(
      detail.deck!.choices.items.find((r) => r.title === title("createAgent"))?.detail,
    ).toBe("Plan with agent");
    detail.deck!.choices.items.find((r) => r.title === title("createAgent"))!.action!();
    expect(c.selected).toHaveBeenCalledWith(tools[7]);
    expect(JSON.stringify(detail)).not.toContain("SeedMaterializer");
    expect(operationPurpose(tools[1]!)).toBe("Returns all cluster node rows.");
    expect(operationPurpose(tools[7]!)).toBe("Create a new AI agent template.");
  });
  it("uses direct form actions only for mutations with a valid catalog label", () => {
    const entries = toolsOf({ tools: [
      { name: "changeOne", x_memql: { app: "settings", kind: "mutation", directAction: "Déconnecter" } },
      { name: "readOne", x_memql: { app: "settings", kind: "query", directAction: "Disconnect" } },
      { name: "changeTwo", x_memql: { app: "settings", kind: "mutation", directAction: "Plan · Disconnect" } },
    ] });
    expect(entries.map(t => t.directAction)).toEqual(["Déconnecter", undefined, undefined]);
  });

  it("displays and searches authored operation labels while dispatching their stable tool IDs", () => {
    const available = toolsOf({
      tools: [
        {
          name: "externalConnectionsMine",
          x_memql: { app: "settings", kind: "query", label: "Your external connections" },
          description: "See the services connected to your account.",
        },
        {
          name: "disconnectExternalConnection",
          x_memql: { app: "settings", kind: "mutation", label: "disconnectExternalConnection", directAction: "Disconnect" },
          title: "Disconnect an external connection",
        },
        {
          name: "savedViews",
          x_memql: { app: "settings", kind: "query", label: "savedViews" },
        },
      ],
    });
    expect(available.map(operationLabel)).toEqual([
      "Your external connections", "Disconnect an external connection", title("savedViews"),
    ]);
    expect(available[1]!.directAction).toBe("Disconnect");
    expect(operationMode(available[1]!)).toBe("Make changes");
    const place = { type: "context" as const, app: "settings", search: "your external" };
    const c = visit(place, available, new Map([["settings", "Settings"]]));
    const choices = c.render().view.deck!.choices.items.filter((entry) => entry.action);
    expect(choices.map((entry) => entry.title)).toEqual(["Your external connections"]);
    expect(choices[0]!.detail).toBe("See the services connected to your account. · Read from cluster");
    choices[0]!.action!();
    expect(c.selected).toHaveBeenCalledWith(expect.objectContaining({ name: "externalConnectionsMine" }));
  });
  it("keeps all operations in one view and moves through fitted rows without opening another route", () => {
    const c = visit({ type: "context", app: "cluster", topic: "Cluster" });
    const {view,input} = c.render();
    expect(view.deck!.choices.items).toHaveLength(7);
    expect(view.actions!.some(a => a.glyph === "next" || a.glyph === "previous")).toBe(false);
    view.deck!.onPages!([0,6],0);
    expect(input("next 1")).toBe(true);
    expect(c.place()).toMatchObject({type:"context",topic:"Cluster",start:6});
    const next = c.render();
    expect(next.view.deck!.sourceKey).toBe(view.deck!.sourceKey);
    next.view.deck!.onPages!([0,6],1);
    expect(next.input("previous")).toBe(true);
    expect(c.place().start).toBe(0);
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
    expect(open).toHaveBeenLastCalledWith(
      expect.objectContaining({
        type: "settings",
        search: "workspace",
        finding: false,
        searches: expect.objectContaining({ active: 1 }),
      }),
    );
    step.mockImplementation(() => false);
    expect(settings.input("next 2 settings", step)).toBe(true);
    expect(step).toHaveBeenLastCalledWith("next", 2);
    expect(settings.input("show 1 setting per page", step)).toBe(true);
    expect(step).toHaveBeenLastCalledWith("show", 1);
    expect(settings.input("give me the previous 2 settings", step)).toBe(true);
    expect(step).toHaveBeenLastCalledWith("previous", 2);
    expect(settings.input("show more")).toBe(true);
    expect(settings.input("why did integration tests fail?", step)).toBe(false);
  });
  it("keeps search groups, selected pages and numeric caps in the same journey while rebuilding results from current permissions", () => {
    const journey = new Journey({ type: "apps", receiptId: "work" });
    journey.positions[0]!.appSelection = "fleet";
    let place = journey.entries[0] as Extract<Place, { type: "apps" }>;
    let registry = new Map([
      ["north", "Northern Fleet"],
      ["south", "Southern Fleet"],
      ["roles", "Roles"],
    ]);
    const render = () =>
      buildCatalog(
        place,
        registry,
        [],
        (next) => {
          expect(journey.replace(place, next, true)).toBe(true);
          place = next as typeof place;
        },
        vi.fn(),
      );
    const directory = () => render().directory!;
    const trail = () => directory().trail!;
    expect(trail().groups.map((g) => g.label)).toEqual(["All apps"]);
    directory().selectStart(2, { limit: 2, origin: 2 });
    render().input("search apps for Fleet");
    expect(trail().active).toBe(1);
    expect(directory().ids).toEqual(["north", "south"]);
    expect(trail().groups.map((g) => g.label)).toEqual([
      "All apps",
      "Search “Fleet”",
    ]);
    expect(trail().transition).toMatchObject({
      serial: 1,
      from: "search-0",
      to: "search-1",
      direction: "forward",
    });
    directory().selectStart(1, { limit: 1, origin: 1 });
    expect(trail().transition?.serial).toBe(1);
    render().input("search for no match");
    expect(directory().ids).toEqual([]);
    expect(trail().active).toBe(2);
    expect(trail().groups).toHaveLength(3);
    render().input("search no Match");
    expect(trail().groups).toHaveLength(3);
    trail().groups[1]!.open();
    expect(directory()).toMatchObject({ start: 1, origin: 1, limit: 1 });
    expect(trail().transition).toMatchObject({
      serial: 3,
      from: "search-2",
      to: "search-1",
      direction: "backward",
    });
    registry = new Map([
      ["south", "Southern Fleet"],
      ["roles", "Roles"],
    ]);
    expect(directory().ids).toEqual(["south"]);
    render().input("clear filter");
    expect(directory()).toMatchObject({
      ids: ["roles", "south"],
      start: 2,
      limit: 2,
      origin: 2,
    });
    expect(trail().active).toBe(0);
    expect(trail().groups).toHaveLength(3);
    render().input("search Roles");
    expect(trail().groups.map((g) => g.label)).toEqual([
      "All apps",
      "Search “Fleet”",
      "Search “no match”",
      "Search “Roles”",
    ]);
    trail().groups[0]!.open(0);
    expect(directory().start).toBe(0);
    expect(directory().limit).toBe(2);
    expect(journey.entries).toHaveLength(1);
    expect(journey.positions[0]?.appSelection).toBe("fleet");
    expect(JSON.stringify(place)).not.toMatch(
      /Northern Fleet|Southern Fleet|"ids"|invoke|callback/,
    );
    const retained = place;
    journey.push({ type: "settings" });
    journey.at(0);
    expect(journey.entries[0]).toBe(retained);
    trail().groups[1]!.open(0);
    expect(journey.entries[1]).toEqual({ type: "settings" });
    expect(directory()).toMatchObject({ start: 0, limit: 1, ids: ["south"] });
  });
  it("filters the full authorized catalog across subjects, supports new apps, and hides removed operations", () => {
    const c = visit({ type: "context", app: "cluster" });
    c.render()
      .view.actions!.find((a) => a.label === "Find operation")!
      .invoke();
    c.render().view.command!.submit("nodes for deployment");
    expect(c.render().input("find why integration tests failed")).toBe(false);
    const match = c.render().view.deck!.choices.items.filter((r) => r.action);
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
