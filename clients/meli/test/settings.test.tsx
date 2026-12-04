import { act, cleanup, render, renderHook } from "@testing-library/react";
import type { ComponentProps } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { directorySearch } from "../src/catalog";
import { AppPicker } from "../src/AppPicker";
import { Settings, workspaceDestinations } from "../src/Settings";
import type { GeneratedUtility } from "../src/GeneratedUtility";
import { useAppearance, useInheritedAppearance } from "../src/appearance";
import { Journey, type Place } from "../src/navigation";
import { singleStop } from "../src/journeyRail";
import type { CanvasView } from "../src/Canvas";

let visual: ComponentProps<typeof GeneratedUtility>;
vi.mock(import("../src/GeneratedUtility"), async (importOriginal) => ({
  ...await importOriginal(),
  GeneratedUtility: (props: ComponentProps<typeof GeneratedUtility>) => {
    visual = props;
    return null;
  },
}));
afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});
const request = vi.fn();
const option = (id: string) => visual.items.find((item) => item.id === id);
const draft = () => visual.controls!.draft!;
const view = (): CanvasView => ({
  key: "utility",
  heading: "",
  position: {},
});

it("previews appearance without writing, saves explicitly, and restores the current preference on cancel", () => {
  let dark = false;
  const media = new EventTarget();
  Object.defineProperty(media, "matches", { get: () => dark });
  vi.stubGlobal("matchMedia", () => media);
  localStorage.setItem("contour.appearance", "dark");
  function Header() {
    return <span>{useAppearance().night ? "Night" : "Day"}</span>;
  }
  const base = view(),
    dismiss = vi.fn();
  const canvas = (workspaceSettings?: () => void) => (
    <>
      <Header />
      <Settings
        accessKey="account"
        register={vi.fn()}
        view={base}
        request={request}
        receiptId="hive"
        dismiss={dismiss}
        search={directorySearch({ type: "settings" }, workspaceSettings ?? vi.fn(), workspaceDestinations)}
        workspace={workspaceSettings ? { tools: [], select: vi.fn() } : undefined}
      />
    </>
  );
  const { rerender, getByText } = render(canvas());
  expect(option("workspace")).toBeUndefined();
  expect(option("dark")?.selected).toBe(true);
  expect(draft().changes).toEqual([]);
  act(() => option("system")!.open!());
  expect(visual.view.appearance!.night).toBe(false);
  expect(localStorage.getItem("contour.appearance")).toBe("dark");
  getByText("Night");
  act(() => {
    dark = true;
    media.dispatchEvent(new Event("change"));
  });
  expect(visual.view.appearance!.night).toBe(true);
  act(() => visual.view.appearance!.toggle());
  expect(option("light")?.selected).toBe(true);
  expect(draft().changes).toEqual(["Appearance would change from Dark to Light."]);
  act(() => draft().close(false));
  expect(dismiss).toHaveBeenCalledOnce();
  expect(localStorage.getItem("contour.appearance")).toBe("dark");
  expect(base.position?.appearanceDraft).toBeUndefined();
  const open = vi.fn();
  rerender(canvas(open));
  act(() => option("workspace")!.open!());
  expect(open).toHaveBeenCalledOnce();
  act(() => option("system")!.open!());
  act(() => draft().close(true));
  expect(localStorage.getItem("contour.appearance")).toBeNull();
  act(() => {
    dark = false;
    media.dispatchEvent(new Event("change"));
  });
  getByText("Day");
  act(() => {
    localStorage.setItem("contour.appearance", "dark");
    window.dispatchEvent(
      new StorageEvent("storage", { key: "contour.appearance" }),
    );
  });
  getByText("Night");
  expect(option("dark")?.selected).toBe(true);
});

it("stages authorized app choices across filtering, drops revoked choices, and opens only on Save", () => {
  const base = view(),
    save = vi.fn(),
    cancel = vi.fn();
  const apps = new Map([
    ["fleet", "Fleet"],
    ["ask", "Ask"],
  ]);
  const picker = (available: Map<string, string>, ids: string[]) => (
    <AppPicker
      accessKey="test-account"
      apps={available}
      tools={[]}
      directory={{ ids, start: 0, sourceKey: "", selectStart: vi.fn() }}
      register={vi.fn()}
      view={base}
      request={request}
      receiptId="hive"
      save={save}
      cancel={cancel}
    />
  );
  const { rerender } = render(picker(apps, ["ask", "fleet"]));
  expect(draft().changes).toEqual([]);
  act(() => option("fleet")!.open!());
  expect(save).not.toHaveBeenCalled();
  rerender(picker(apps, ["ask"]));
  expect(visual.view.subtitle).toContain("Fleet selected");
  expect(draft().changes).toEqual(["App selection would change from None to Fleet."]);
  act(() => draft().close(true));
  expect(base.position?.appSelection).toBeUndefined();
  expect(draft().changes).toEqual([]);
  rerender(picker(apps, ["ask", "fleet"]));
  act(() => option("fleet")!.open!());
  expect(save).toHaveBeenCalledWith("fleet");
  rerender(picker(new Map([["ask", "Ask"]]), ["ask"]));
  expect(draft().changes).toEqual([]);
  act(() => option("ask")!.open!());
  act(() => draft().close(false));
  expect(cancel).toHaveBeenCalledOnce();
  expect(base.position?.appSelection).toBeUndefined();
  expect(save).toHaveBeenCalledOnce();
});

it("searches current settings locally while preserving the staged appearance through filtering, empty results and navigation", () => {
  const base = view(),
    dismiss = vi.fn(),
    workspace = vi.fn();
  const journey = new Journey({ type: "settings" });
  let place = journey.entries[0] as Extract<Place, { type: "settings" }>;
  const register = vi.fn();
  const canvas = (canManage: boolean, accessKey = "account") => {
    const search = directorySearch(place, (next) => {
      expect(journey.replace(place, next, true)).toBe(true);
      place = next as typeof place;
    }, canManage ? workspaceDestinations : undefined);
    return (
      <Settings
        accessKey={accessKey}
        register={register}
        view={{ ...base, position: journey.positions[0] }}
        search={search}
        request={request}
        receiptId="origin"
        dismiss={dismiss}
        workspace={canManage ? { tools: [], select: workspace } : undefined}
      />
    );
  };
  const { rerender } = render(canvas(false));
  expect(visual.sectionField).toBe("category");
  expect(visual.pagination).toMatchObject({
    noun: "Settings",
    filtered: false,
    register,
  });
  const navigation = () => visual.pagination!;
  const trail = () => navigation().trail!;
  const authorized = trail().authorityKey;
  expect(trail().groups.map((g) => g.label)).toEqual(["All settings"]);
  act(() => navigation().selectStart(2, { origin: 2, limit: 1 }));
  rerender(canvas(false));
  act(() => option("dark")!.open!());
  act(() => visual.view.actions![0]!.invoke());
  rerender(canvas(false));
  expect(visual.view.command).toMatchObject({
    label: "Search",
    placeholder: "Search settings…",
  });
  act(() => visual.view.command!.submit("Dark"));
  rerender(canvas(false));
  expect(visual.items.map((item) => item.id)).toEqual(["dark"]);
  expect(navigation()).toMatchObject({ filtered: true, start: 0, limit: 1 });
  expect(trail()).toMatchObject({ active: 1, authorityKey: authorized });
  expect(option("dark")?.selected).toBe(true);
  act(() => visual.view.actions![0]!.invoke());
  rerender(canvas(false));
  act(() => visual.view.command!.submit("workspace"));
  rerender(canvas(false));
  expect(visual.items).toEqual([]);
  expect(visual.view.subtitle).toContain("No matches");
  expect(trail().groups.map((g) => g.label)).toEqual([
    "All settings",
    "Search “Dark”",
    "Search “workspace”",
  ]);
  expect(trail()).toMatchObject({ active: 2, authorityKey: authorized });
  expect(draft().changes).toEqual(["Appearance would change from Follow device to Dark."]);
  rerender(canvas(true));
  expect(trail().authorityKey).not.toBe(authorized);
  expect(visual.items.map((item) => item.id)).toEqual(["workspace"]);
  act(() => option("workspace")!.open!());
  expect(workspace).not.toHaveBeenCalled();
  rerender(canvas(true));
  expect(navigation().noun).toBe("Workspace settings");
  expect(visual.items).toEqual([]);
  act(() => trail().groups[2]!.open(0));
  rerender(canvas(true));
  const origin = place;
  journey.push({ type: "apps" });
  expect(journey.at(0)).toEqual(origin);
  rerender(canvas(false));
  expect(visual.items).toEqual([]);
  expect(trail().authorityKey).toBe(authorized);
  act(() => visual.controls!.clearFilter!.invoke());
  rerender(canvas(false));
  expect(visual.items).toHaveLength(3);
  expect(navigation()).toMatchObject({
    start: 2,
    origin: 2,
    limit: 1,
    filtered: false,
  });
  expect(trail().active).toBe(0);
  act(() => trail().groups[1]!.open(0));
  rerender(canvas(false));
  expect(visual.items.map((item) => item.id)).toEqual(["dark"]);
  expect(option("dark")?.selected).toBe(true);
  rerender(canvas(false, "new account"));
  expect(trail().authorityKey).not.toBe(authorized);
  rerender(canvas(false));
  expect(trail().authorityKey).toBe(authorized);
  expect(option("dark")?.selected).toBe(true);
  act(() => draft().close(true));
  expect(localStorage.getItem("contour.appearance")).toBe("dark");
  expect(dismiss).toHaveBeenCalledOnce();
});

it("only authorizes page turns across an unchanged live app/operation scope and keeps the search trail out of app data", () => {
  const base = view(),
    save = vi.fn();
  const registry = new Map([
    ["fleet", "Fleet"],
    ["ask", "Ask"],
  ]);
  const trail = {
    active: 1,
    groups: [
      { id: "all", label: "All apps", start: 0, open: vi.fn() },
      { id: "match", label: "Search “Fleet”", start: 0, open: vi.fn() },
    ],
  };
  const tool = {
    app: "fleet",
    kind: "query",
    name: "machines",
    input: {},
    output: {},
    description: "",
  };
  const ui = (
    ids: string[],
    apps = registry,
    name = "machines",
    accessKey = "actor-a",
  ) => (
    <AppPicker
      apps={apps}
      accessKey={accessKey}
      tools={[{ ...tool, name }]}
      directory={{
        ids,
        start: 0,
        sourceKey: "match",
        selectStart: vi.fn(),
        trail,
      }}
      register={vi.fn()}
      view={base}
      request={request}
      receiptId="work"
      save={save}
      cancel={vi.fn()}
    />
  );
  const { rerender } = render(ui(["fleet"]));
  const key = visual.pagination!.trail!.authorityKey;
  act(() => option("fleet")!.open!());
  rerender(ui(["ask"]));
  expect(visual.pagination!.trail!.authorityKey).toBe(key);
  expect(visual.view.subtitle).toContain("Fleet selected");
  expect(visual.items.map((item) => item.id)).toEqual(["ask"]);
  expect(JSON.stringify(visual.items)).not.toContain("Search “Fleet”");
  rerender(ui(["ask"], registry, "newMachineQuery"));
  expect(visual.pagination!.trail!.authorityKey).not.toBe(key);
  rerender(ui(["ask"], new Map([["ask", "Ask"]])));
  expect(visual.pagination!.trail!.authorityKey).not.toBe(key);
  expect(draft().changes).toEqual([]);
  rerender(ui(["ask"], registry, "machines", "actor-b"));
  expect(visual.pagination!.trail!.authorityKey).not.toBe(key);
});

it("rolls to current Workspace operations, keeps the appearance draft, and removes revoked destinations", () => {
  vi.stubGlobal("matchMedia", () => new EventTarget());
  const select = vi.fn(), startWork = vi.fn(), dismiss = vi.fn();
  const base = view(), journey = new Journey({ type: "settings" });
  let place = journey.entries[0] as Extract<Place, { type: "settings" }>;
  const query = { app: "settings", kind: "query", name: "externalConnectionsMine",
    description: "List your external connections.", input: {}, output: {} };
  const command = { ...query, kind: "mutation", name: "disconnectExternalConnection", directAction: "Disconnect" };
  const unrelated = { ...query, app: "other", name: "privateOperation" };
  const ui = (allowed: boolean, tools = [command, query, unrelated]) => {
    const search = directorySearch(place, (next) => {
      expect(journey.replace(place, next, true)).toBe(true);
      place = next as typeof place;
    }, allowed ? workspaceDestinations : undefined);
    return <Settings accessKey="account" receiptId="settings" view={base} request={request}
      search={search} dismiss={dismiss} register={vi.fn()}
      workspace={allowed ? { tools, select, startWork } : undefined} />;
  };
  const mounted = render(ui(true));
  act(() => option("dark")!.open!());
  act(() => option("workspace")!.open!({ group: "search-0/layout-1", start: 2 }));
  mounted.rerender(ui(true));
  expect(journey.entries).toHaveLength(1);
  expect(visual.pagination!.trail!.groups[1]!.after).toEqual({ group: "search-0", start: 2 });
  expect(visual.controls).toBeUndefined();
  expect(visual.items.map((i) => i.id)).toEqual([query.name, command.name]);
  expect(option(query.name)!.data.category).toBe("Read from cluster");
  expect(option(command.name)!.data.category).toBe("Make changes");
  expect(visual.view.appearance!.night).toBe(true);
  expect(localStorage.getItem("contour.appearance")).toBeNull();
  act(() => option(query.name)!.open!());
  act(() => option(command.name)!.open!());
  expect(select.mock.calls).toEqual([[query], [command]]);
  expect(dismiss).not.toHaveBeenCalled();
  expect(base.position?.appearanceDraft).toBe("dark");
  act(() => visual.view.actions!.find((action) => action.label === "Start work here")!.invoke());
  expect(startWork).toHaveBeenCalledOnce();
  const authority = visual.pagination!.trail!.authorityKey;
  mounted.rerender(ui(true, [query]));
  expect(option(command.name)).toBeUndefined();
  expect(visual.pagination!.trail!.authorityKey).not.toBe(authority);
  act(() => visual.view.actions![0]!.invoke());
  mounted.rerender(ui(true, [query]));
  act(() => visual.view.command!.submit("external"));
  mounted.rerender(ui(true, [query]));
  expect(visual.pagination!.trail!.active).toBe(2);
  expect(Object.keys(visual.controls!)).toEqual(["clearFilter"]);
  expect(visual.items.map((i) => i.id)).toEqual([query.name]);
  act(() => visual.controls!.clearFilter!.invoke());
  mounted.rerender(ui(true, [query]));
  expect(visual.pagination!.trail!.active).toBe(1);
  mounted.rerender(ui(false));
  expect(visual.pagination!.trail!.groups.map((g) => g.label)).toEqual(["All settings"]);
  expect(visual.items.map((i) => i.id)).toEqual(["system", "light", "dark"]);
  expect(option("dark")!.selected).toBe(true);
  expect(startWork).toHaveBeenCalledOnce();
});

it("previews a staged theme throughout a Settings drill and returns the theme control to the saved preference after leaving it", () => {
  vi.stubGlobal("matchMedia", () => new EventTarget());
  localStorage.setItem("contour.appearance", "light");
  const journey = new Journey({ type: "settings" });
  const owner = journey.positions[0]!;
  owner.appearanceDraft = "dark";
  journey.push({ type: "operation", app: "settings", tool: "externalConnectionsMine" });
  const { result, rerender } = renderHook(() => useInheritedAppearance(journey.settingsAppearanceOwner));
  expect(result.current?.night).toBe(true);
  journey.push({ type: "result", app: "settings", tool: "externalConnectionsMine", label: "Connection",
    schema: {}, data: {}, path: "root/record" });
  rerender();
  act(() => result.current!.toggle());
  expect(result.current?.night).toBe(false);
  expect(owner.appearanceDraft).toBe("light");
  act(() => result.current!.toggle());
  expect(owner.appearanceDraft).toBe("dark");
  expect(localStorage.getItem("contour.appearance")).toBe("light");
  journey.push({ type: "apps" });
  journey.push({ type: "operation", app: "settings", tool: "externalConnectionsMine" });
  rerender();
  expect(result.current).toBeUndefined();
  journey.at(1);
  rerender();
  expect(result.current?.night).toBe(true);
  journey.at(0);
  expect(journey.settingsAppearanceOwner).toBe(owner);
});

it("recovers the originating preview when an archived Workspace operation is revisited from a sibling view", () => {
  const journey = new Journey({ type: "settings" });
  const owner = journey.positions[0]!;
  owner.appearanceDraft = "dark";
  const bind = (label: string) => journey.rail.forVisit(journey.positions, journey.index,
    (step) => journey.at(step), (place, id) => journey.push(place, id)).bind(singleStop(label), label);
  bind("Settings");
  journey.push({ type: "operation", app: "settings", tool: "externalConnectionsMine" });
  bind("Your connections");
  journey.at(0);
  bind("Settings");
  journey.push({ type: "notifications" });
  const rail = bind("Notices");
  expect(journey.settingsAppearanceOwner).toBeUndefined();
  const connection = Array.from({ length: rail.count }, (_, i) => rail.at(i))
    .find((stop) => stop.description === "Your connections")!;
  connection.open();
  expect(journey.entries[journey.index - 1]?.type).toBe("notifications");
  expect(journey.settingsAppearanceOwner).toBe(owner);
});
